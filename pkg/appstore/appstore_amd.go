package appstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/majd/ipatool/v2/internal/storeauth"
)

type amdWarmupState struct {
	done    chan struct{}
	session *storeauth.StoreAMDSession
	err     error
}

// prewarmStoreAMD asynchronously loads Store AMD assets and boots the emulated
// ADI and AppleMediaServices runtimes so they overlap with network lookups.
func (t *appstore) prewarmStoreAMD(ctx context.Context) {
	if t.authBackend == nil || t.keychain == nil {
		return
	}

	if ctx == nil {
		ctx = context.Background()
	}

	if ctx.Err() != nil {
		return
	}

	t.authStateMu.Lock()
	defer t.authStateMu.Unlock()

	if t.amdSession != nil || t.amdWarmup != nil {
		return
	}

	if len(t.anisetteState) == 0 && !t.anisetteLoaded {
		t.anisetteState, _ = t.keychain.Get(anisetteKeychainKey)
		t.anisetteLoaded = true
	}

	if len(t.anisetteState) == 0 {
		return
	}

	stateCopy := bytes.Clone(t.anisetteState)
	warmup := &amdWarmupState{done: make(chan struct{})}
	t.amdWarmup = warmup

	go func() {
		defer close(warmup.done)

		session, err := storeauth.OpenStoreAMDSession(ctx, stateCopy)
		warmup.session = session
		warmup.err = err
	}()
}

// resetStoreAMDSession closes any cached or in-flight AMD session when the
// underlying anisette provisioning state changes. Caller must hold authStateMu.
func (t *appstore) resetStoreAMDSessionLocked() {
	t.anisetteLoaded = false

	if t.amdSession != nil {
		_ = t.amdSession.Close()
		t.amdSession = nil
	}

	if warmup := t.amdWarmup; warmup != nil {
		t.amdWarmup = nil

		go func() {
			<-warmup.done

			if warmup.session != nil {
				_ = warmup.session.Close()
			}
		}()
	}
}

func (t *appstore) storeAMDProof(ctx context.Context, endpoint string, hardwareID []byte) (map[string]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	if len(hardwareID) != 6 {
		return nil, errors.New("store AMD proof requires a six-byte device GUID")
	}

	if !isStoreAMDCommerceURL(endpoint) {
		return nil, errors.New("store AMD proof endpoint is not allowlisted")
	}

	t.authStateMu.Lock()
	defer t.authStateMu.Unlock()

	if len(t.anisetteState) == 0 && !t.anisetteLoaded && t.keychain != nil {
		t.anisetteState, _ = t.keychain.Get(anisetteKeychainKey)
		t.anisetteLoaded = true
	}

	if t.amdSession == nil && t.amdWarmup != nil {
		warmup := t.amdWarmup
		t.amdWarmup = nil

		select {
		case <-warmup.done:
			if warmup.err == nil && warmup.session != nil {
				t.amdSession = warmup.session
			}
		case <-ctx.Done():
			go func() {
				<-warmup.done

				if warmup.session != nil {
					_ = warmup.session.Close()
				}
			}()

			return nil, fmt.Errorf("generate Store AMD proof: %w", ctx.Err())
		}
	}

	var (
		proof map[string]string
		state []byte
		err   error
	)

	if t.amdSession != nil {
		proof, state, err = t.amdSession.Headers(endpoint, hardwareID)
		if err != nil {
			_ = t.amdSession.Close()
			t.amdSession = nil
		}
	}

	if proof == nil {
		session, openErr := storeauth.OpenStoreAMDSession(ctx, t.anisetteState)
		if openErr != nil {
			return nil, fmt.Errorf("generate Store AMD proof: %w", openErr)
		}

		proof, state, err = session.Headers(endpoint, hardwareID)
		if err != nil {
			_ = session.Close()

			return nil, fmt.Errorf("generate Store AMD proof: %w", err)
		}

		t.amdSession = session
	}

	if t.keychain == nil {
		return nil, errors.New("keychain is not configured")
	}

	if err = t.keychain.Set(anisetteKeychainKey, state); err != nil {
		return nil, fmt.Errorf("save Store AMD state: %w", err)
	}

	t.anisetteState = state

	return proof, nil
}

func isStoreAMDCommerceURL(endpoint string) bool {
	if strings.Contains(endpoint, "#") {
		return false
	}

	parsed, err := url.ParseRequestURI(endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Fragment != "" ||
		parsed.RawPath != "" || parsed.Opaque != "" || (parsed.Port() != "" && parsed.Port() != "443") {
		return false
	}

	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil || parsed.ForceQuery || len(query) != 1 {
		return false
	}

	values, ok := query["guid"]
	if !ok || len(values) != 1 || values[0] == "" {
		return false
	}

	host := strings.ToLower(parsed.Hostname())
	switch host {
	case downloadDispatchDomain:
		switch parsed.Path {
		case entDownloadPath, redownloadProductPath, updateProductPath:
			return true
		}
	default:
		if !isStoreBuyHost(host) {
			return false
		}

		switch parsed.Path {
		case PrivateAppStoreAPIPathDownload:
			return true
		}
	}

	return false
}

func isStoreBuyHost(host string) bool {
	if host == PrivateAppStoreAPIDomain {
		return true
	}

	const suffix = "-" + PrivateAppStoreAPIDomain

	pod := strings.TrimSuffix(host, suffix)
	if pod == host || len(pod) < 2 || pod[0] != 'p' {
		return false
	}

	for _, digit := range pod[1:] {
		if digit < '0' || digit > '9' {
			return false
		}
	}

	return true
}
