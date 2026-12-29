package appstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// lockAuthState protects a complete read-modify-write, including proof generation.
func (t *appstore) lockAuthState(ctx context.Context) (func(), error) {
	for ctx.Err() == nil {
		unlock, err := t.tryLockAuthState()
		if err != nil || unlock != nil {
			return unlock, err
		}

		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}

	return nil, fmt.Errorf("lock authentication state: %w", ctx.Err())
}

// tryLockAuthState returns a nil unlock function on contention. Leave the file
// in place so all processes lock the same inode, even after an unclean exit.
func (t *appstore) tryLockAuthState() (func(), error) {
	if !t.authStateMu.TryLock() {
		return nil, nil
	}

	if t.stateDirectory == "" {
		return t.authStateMu.Unlock, nil
	}

	file, err := os.OpenFile(filepath.Join(t.stateDirectory, "auth.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.authStateMu.Unlock()

		return nil, fmt.Errorf("open authentication lock: %w", err)
	}

	locked, err := tryLockFile(file)
	if !locked {
		_ = file.Close()
		t.authStateMu.Unlock()

		return nil, err
	}

	return func() {
		_ = file.Close()
		t.authStateMu.Unlock()
	}, nil
}
