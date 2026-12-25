package appstore

import (
	"bytes"
	"context"
	"crypto/aes"
	"io"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("native macOS package decrypter", func() {
	var (
		key [aes.BlockSize]byte
		iv  [aes.BlockSize]byte
	)

	BeforeEach(func() {
		for index := range aes.BlockSize {
			key[index] = byte(index + 1)
			iv[index] = byte(0xf0 - index)
		}
	})

	It("decrypts protected sector prefixes, preserves clear tails, and resets CBC at 32 KiB boundaries", func() {
		plaintext := make([]byte, 2*macPackageReadSize+macPackageSectorSize+79)
		for index := range plaintext {
			plaintext[index] = byte(index*31 + 7)
		}
		encrypted := encryptTestMacPackage(key, iv, plaintext)

		for sectorStart := 0; sectorStart < len(plaintext); sectorStart += macPackageSectorSize {
			clearStart := min(sectorStart+macPackageProtectedPrefix, len(plaintext))
			clearEnd := min(sectorStart+macPackageSectorSize, len(plaintext))
			Expect(encrypted[clearStart:clearEnd]).To(Equal(plaintext[clearStart:clearEnd]))
		}

		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(decrypter.Close)

		var output bytes.Buffer
		written, err := decrypter.Decrypt(context.Background(), &output, &oneByteReader{data: encrypted})
		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(Equal(int64(len(plaintext))))
		Expect(output.Bytes()).To(Equal(plaintext))
	})

	It("leaves a final incomplete AES block untouched", func() {
		plaintext := []byte("short final")
		encrypted := encryptTestMacPackage(key, iv, plaintext)
		Expect(encrypted).To(Equal(plaintext))

		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		Expect(err).NotTo(HaveOccurred())
		var output bytes.Buffer
		written, err := decrypter.Decrypt(context.Background(), &output, bytes.NewReader(encrypted))
		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(Equal(int64(len(plaintext))))
		Expect(output.Bytes()).To(Equal(plaintext))
	})

	It("honors cancellation before reading", func() {
		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		written, err := decrypter.Decrypt(ctx, io.Discard, bytes.NewReader(make([]byte, macPackageSectorSize)))
		Expect(written).To(BeZero())
		Expect(err).To(MatchError(ContainSubstring(context.Canceled.Error())))
	})

	It("reports short writes", func() {
		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		Expect(err).NotTo(HaveOccurred())

		written, err := decrypter.Decrypt(context.Background(), nativeShortWriter{}, bytes.NewReader(make([]byte, aes.BlockSize)))
		Expect(written).To(Equal(int64(1)))
		Expect(err).To(MatchError(ContainSubstring(io.ErrShortWrite.Error())))
	})

	It("zeroes material and rejects use after close", func() {
		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		Expect(err).NotTo(HaveOccurred())
		Expect(decrypter.Close()).To(Succeed())
		Expect(decrypter.key).To(BeZero())
		Expect(decrypter.iv).To(BeZero())

		_, err = decrypter.Decrypt(context.Background(), io.Discard, bytes.NewReader(nil))
		Expect(err).To(MatchError(ContainSubstring("closed")))
		Expect(decrypter.Close()).To(Succeed())
	})
})

func encryptTestMacPackage(key, iv [aes.BlockSize]byte, plaintext []byte) []byte {
	block, err := aes.NewCipher(key[:])
	Expect(err).NotTo(HaveOccurred())

	encrypted := append([]byte(nil), plaintext...)

	var input [aes.BlockSize]byte

	for chunkStart := 0; chunkStart < len(encrypted); chunkStart += macPackageReadSize {
		chunkEnd := min(chunkStart+macPackageReadSize, len(encrypted))
		chain := iv

		for sectorStart := chunkStart; sectorStart < chunkEnd; sectorStart += macPackageSectorSize {
			sectorEnd := min(sectorStart+macPackageSectorSize, chunkEnd)
			protectedEnd := min(sectorStart+macPackageProtectedPrefix, sectorEnd)
			protectedEnd -= (protectedEnd - sectorStart) % aes.BlockSize

			for offset := sectorStart; offset < protectedEnd; offset += aes.BlockSize {
				for index := range aes.BlockSize {
					input[index] = encrypted[offset+index] ^ chain[index]
				}

				block.Encrypt(encrypted[offset:offset+aes.BlockSize], input[:])
				copy(chain[:], encrypted[offset:offset+aes.BlockSize])
			}
		}
	}

	return encrypted
}

type oneByteReader struct {
	data []byte
}

func (r *oneByteReader) Read(buffer []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}

	buffer[0] = r.data[0]
	r.data = r.data[1:]

	return 1, nil
}

type nativeShortWriter struct{}

func (nativeShortWriter) Write([]byte) (int, error) {
	return 1, nil
}

func BenchmarkNativeMacPackageDecrypter(b *testing.B) {
	input := make([]byte, 32<<20)

	var (
		key [aes.BlockSize]byte
		iv  [aes.BlockSize]byte
	)

	b.SetBytes(int64(len(input)))
	b.ResetTimer()

	for range b.N {
		decrypter, err := newNativeMacPackageDecrypter(key, iv)
		if err != nil {
			b.Fatal(err)
		}

		if _, err := decrypter.Decrypt(context.Background(), io.Discard, bytes.NewReader(input)); err != nil {
			b.Fatal(err)
		}
	}
}
