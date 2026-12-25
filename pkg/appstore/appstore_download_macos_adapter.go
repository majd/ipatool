package appstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/majd/ipatool/v2/internal/sap/assets"
	"github.com/majd/ipatool/v2/internal/sap/machine"
)

func defaultMacPackageDecrypterFactory(ctx context.Context, hardwareID, dpInfo []byte) (macPackageDecrypter, error) {
	bundle, err := assets.LoadStoreAgent(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load SAP assets: %w", err)
	}

	agent, err := machine.OpenStoreAgent(ctx, bundle, hardwareID, dpInfo)
	if err != nil {
		return nil, fmt.Errorf("failed to open StoreAgent: %w", err)
	}

	key, iv, materialErr := agent.PackageDecryptionMaterial()
	defer clear(key[:])
	defer clear(iv[:])

	closeErr := agent.Close()
	if materialErr != nil {
		return nil, errors.Join(fmt.Errorf("failed to read StoreAgent package material: %w", materialErr), closeErr)
	}

	if closeErr != nil {
		return nil, fmt.Errorf("failed to close StoreAgent after deriving package material: %w", closeErr)
	}

	decrypter, err := newNativeMacPackageDecrypter(key, iv)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize native package decrypter: %w", err)
	}

	return decrypter, nil
}
