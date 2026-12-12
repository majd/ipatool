package storeauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/majd/ipatool/v2/internal/sap/assets"
	"github.com/majd/ipatool/v2/internal/sap/machine"
	"github.com/majd/ipatool/v2/internal/store/emulator"
	"github.com/majd/ipatool/v2/internal/store/profile"
)

// StoreAMDSession keeps the emulated AppleMediaServices and com.apple.adid
// runtimes warm across multiple Store AMD header calculations within a process.
type StoreAMDSession struct {
	mu        sync.Mutex
	state     *anisetteState
	adi       *machine.ModernADI
	framework *emulator.Runtime
	calls     int
}

// OpenStoreAMDSession loads the required Store AMD assets and boots the
// emulated ADI and AppleMediaServices runtimes concurrently.
func OpenStoreAMDSession(ctx context.Context, encoded []byte) (*StoreAMDSession, error) {
	if ctx == nil {
		return nil, errors.New("store AMD context is nil")
	}

	state, err := decodeAnisetteState(encoded)
	if err != nil {
		return nil, err
	}

	if len(state.Provisioning) == 0 {
		return nil, errors.New("store AMD state is not provisioned; run 'ipatool auth login' to authenticate")
	}

	var (
		bundle      assets.Bundle
		bundleErr   error
		bundleReady = make(chan struct{})
		prepared    profile.Data
		profileErr  error
		profileDone = make(chan struct{})
	)

	go func() {
		defer close(bundleReady)

		bundle, bundleErr = assets.LoadStoreAMD(ctx)
	}()

	go func() {
		defer close(profileDone)

		prepared, profileErr = profile.Load(ctx)
	}()

	// Wait only for the 3 AMD assets (~18ms) before booting ADI, while
	// profile.Load continues concurrently on another core.
	<-bundleReady

	if bundleErr != nil {
		<-profileDone

		return nil, fmt.Errorf("load Store AMD assets: %w", bundleErr)
	}

	var (
		adi          *machine.ModernADI
		adiErr       error
		framework    *emulator.Runtime
		frameworkErr error
		bootWG       sync.WaitGroup
	)

	bootWG.Add(2)

	go func() {
		defer bootWG.Done()

		adi, adiErr = machine.OpenModernADIForXPC(ctx, bundle, state.Identifier, state.Provisioning)
	}()

	go func() {
		defer bootWG.Done()

		<-profileDone

		if profileErr != nil {
			frameworkErr = fmt.Errorf("load Store AMD framework profile: %w", profileErr)

			return
		}

		framework, frameworkErr = emulator.OpenForAMD(ctx, bundle.AppleMediaServices, prepared)
	}()

	bootWG.Wait()

	if adiErr != nil {
		if framework != nil {
			_ = framework.Close()
		}

		return nil, fmt.Errorf("open Store AMD service: %w", adiErr)
	}

	if frameworkErr != nil {
		_ = adi.Close()

		return nil, fmt.Errorf("open Store AMD framework: %w", frameworkErr)
	}

	return &StoreAMDSession{
		state:     state,
		adi:       adi,
		framework: framework,
	}, nil
}

// Headers computes X-Apple-AMD and X-Apple-AMD-M for endpoint and returns the
// updated persisted anisette state.
func (s *StoreAMDSession) Headers(endpoint string, hardwareID []byte) (map[string]string, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.adi == nil || s.framework == nil {
		return nil, nil, errors.New("store AMD session is closed")
	}

	headers, err := s.framework.StoreAMDHeaders(endpoint, hardwareID, func(service string, request []byte) ([]byte, error) {
		if service != "com.apple.adid" {
			return nil, fmt.Errorf("unsupported Store AMD XPC service %s", service)
		}

		return s.adi.ExchangeXPC(request)
	})
	if err != nil {
		return nil, nil, fmt.Errorf("run Store AMD framework: %w", err)
	}

	s.calls++

	s.state.Provisioning, err = s.adi.State()
	if err != nil {
		return nil, nil, fmt.Errorf("persist Store AMD state: %w", err)
	}

	updated, err := json.Marshal(s.state)
	if err != nil {
		return nil, nil, errors.New("encode Store AMD state")
	}

	return headers, updated, nil
}

// Close releases all emulated runtimes held by the session.
func (s *StoreAMDSession) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var err error
	if s.framework != nil {
		err = errors.Join(err, s.framework.Close())
		s.framework = nil
	}

	if s.adi != nil {
		err = errors.Join(err, s.adi.Close())
		s.adi = nil
	}

	return err
}

// StoreAMDHeaders executes AppleMediaServices' type-2 anisette flow and its
// com.apple.adid dependency entirely inside the pinned Unicorn runtimes.
func StoreAMDHeaders(ctx context.Context, encoded []byte, endpoint string, hardwareID []byte) (map[string]string, []byte, error) {
	session, err := OpenStoreAMDSession(ctx, encoded)
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = session.Close() }()

	return session.Headers(endpoint, hardwareID)
}
