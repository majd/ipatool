package appstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	macPackageSectorSize      = 512
	macPackageProtectedPrefix = 112
	macPackageReadSize        = 32 << 10
)

type nativeMacPackageDecrypter struct {
	mu     sync.Mutex
	key    [aes.BlockSize]byte
	iv     [aes.BlockSize]byte
	closed bool
}

func newNativeMacPackageDecrypter(key, iv [aes.BlockSize]byte) (*nativeMacPackageDecrypter, error) {
	if _, err := aes.NewCipher(key[:]); err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}

	return &nativeMacPackageDecrypter{key: key, iv: iv}, nil
}

func (d *nativeMacPackageDecrypter) Decrypt(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	if d == nil {
		return 0, errors.New("native macOS package decrypter is nil")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return 0, errors.New("native macOS package decrypter is closed")
	}

	if ctx == nil {
		return 0, errors.New("native macOS package decryption context is nil")
	}

	if dst == nil {
		return 0, errors.New("native macOS package decryption destination is nil")
	}

	if src == nil {
		return 0, errors.New("native macOS package decryption source is nil")
	}

	block, err := aes.NewCipher(d.key[:])
	if err != nil {
		return 0, fmt.Errorf("create native macOS package AES cipher: %w", err)
	}

	buffer := make([]byte, macPackageReadSize)
	defer clear(buffer)

	var written int64

	for {
		if err := ctx.Err(); err != nil {
			return written, fmt.Errorf("decrypt native macOS package stream: %w", err)
		}

		count, readErr := io.ReadFull(src, buffer)
		if count != 0 {
			chunk := buffer[:count]
			// StoreAgent treats each 32 KiB call as an independent CBC stream.
			chain := d.iv
			decryptMacPackageChunk(block, chain[:], chunk)

			n, writeErr := dst.Write(chunk)
			written += int64(n)

			if writeErr != nil {
				return written, fmt.Errorf("write decrypted native macOS package stream: %w", writeErr)
			}

			if n != len(chunk) {
				return written, fmt.Errorf("write decrypted native macOS package stream: %w", io.ErrShortWrite)
			}
		}

		switch {
		case readErr == nil:
			continue
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			return written, nil
		default:
			return written, fmt.Errorf("read encrypted native macOS package stream: %w", readErr)
		}
	}
}

// decryptMacPackageChunk decrypts the seven AES blocks at the start of every
// 512-byte sector. CBC chaining spans sectors within the 32 KiB chunk; the
// remaining 400 bytes of each sector are stored in the clear.
func decryptMacPackageChunk(block cipher.Block, chain, chunk []byte) {
	var ciphertext [aes.BlockSize]byte

	for sectorStart := 0; sectorStart < len(chunk); sectorStart += macPackageSectorSize {
		sectorEnd := min(sectorStart+macPackageSectorSize, len(chunk))
		protectedEnd := min(sectorStart+macPackageProtectedPrefix, sectorEnd)
		protectedEnd -= (protectedEnd - sectorStart) % aes.BlockSize

		for offset := sectorStart; offset < protectedEnd; offset += aes.BlockSize {
			copy(ciphertext[:], chunk[offset:offset+aes.BlockSize])
			block.Decrypt(chunk[offset:offset+aes.BlockSize], ciphertext[:])

			for index := range aes.BlockSize {
				chunk[offset+index] ^= chain[index]
			}

			copy(chain, ciphertext[:])
		}
	}
}

func (d *nativeMacPackageDecrypter) Close() error {
	if d == nil {
		return nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil
	}

	clear(d.key[:])
	clear(d.iv[:])
	d.closed = true

	return nil
}
