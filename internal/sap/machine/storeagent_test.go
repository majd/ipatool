package machine

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/majd/ipatool/v2/internal/sap/unicorn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("StoreAgent", func() {
	Describe("profile", func() {
		It("pins the verified image base and entry offsets", func() {
			Expect(storeAgentBase).To(Equal(uint64(0x00001000c0000000)))
			Expect(storeAgentGlobalInit).To(Equal(storeAgentBase + 0x1312fc))
			Expect(storeAgentSessionInit).To(Equal(storeAgentBase + 0x13ac60))
			Expect(storeAgentDecryptEntry).To(Equal(storeAgentBase + 0x175390))
			Expect(storeAgentGlobalClose).To(Equal(storeAgentBase + 0x130eb4))
			Expect(coreFPMaterialReady).To(Equal(coreFPBase + 0x1ca7e8))
		})

		It("decodes the transient package key and IV", func() {
			var material [3 * packageBlockSize]byte
			for index := range packageBlockSize {
				material[packageBlockSize+index] = byte(index) ^ storeAgentMaterialMask
				material[2*packageBlockSize+index] = byte(index+packageBlockSize) ^ storeAgentMaterialMask
			}

			key, iv := decodeStoreAgentPackageMaterial(material[:])
			Expect(key[:]).To(Equal([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}))
			Expect(iv[:]).To(Equal([]byte{16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}))
		})

		It("adds only the StoreAgent synchronization aliases", func() {
			machine := newGinkgoServiceMachine(shimOptions{zeroReturnAliases: storeAgentZeroReturnAliases})

			for _, name := range storeAgentZeroReturnAliases {
				address, ok := machine.services.symbols[name]
				Expect(ok).To(BeTrue(), name)
				Expect(machine.invoke(address)).To(Equal(uint64(0)))
			}
		})

		It("does not add StoreAgent aliases to the default SAP profile", func() {
			machine := newGinkgoServiceMachine(shimOptions{})
			address, err := machine.services.resolve("_pthread_mutex_init")
			Expect(err).NotTo(HaveOccurred())
			_, err = machine.invoke(address)
			Expect(err).To(MatchError(ContainSubstring("unsupported import _pthread_mutex_init")))
		})
	})

	Describe("streaming decryption", func() {
		It("uses full 0x8000 chunks and a final partial chunk", func() {
			input := bytes.Repeat([]byte{0x3c}, 2*storeAgentChunkSize+17)
			var output bytes.Buffer
			var sizes []int

			written, err := decryptStream(context.Background(), &output, bytes.NewReader(input), func(chunk []byte) error {
				sizes = append(sizes, len(chunk))
				for index := range chunk {
					chunk[index] ^= 0xff
				}

				return nil
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(written).To(Equal(int64(len(input))))
			Expect(sizes).To(Equal([]int{storeAgentChunkSize, storeAgentChunkSize, 17}))
			Expect(output.Bytes()).To(Equal(bytes.Repeat([]byte{0xc3}, len(input))))
		})

		It("does not invoke the decryptor for an empty stream", func() {
			called := false
			written, err := decryptStream(context.Background(), io.Discard, bytes.NewReader(nil), func([]byte) error {
				called = true

				return nil
			})

			Expect(err).NotTo(HaveOccurred())
			Expect(written).To(BeZero())
			Expect(called).To(BeFalse())
		})

		It("writes a partial read before returning its source error", func() {
			sourceErr := errors.New("source failed")
			source := io.MultiReader(bytes.NewReader([]byte("partial")), errorReader{err: sourceErr})
			var output bytes.Buffer

			written, err := decryptStream(context.Background(), &output, source, func(chunk []byte) error {
				return nil
			})

			Expect(written).To(Equal(int64(len("partial"))))
			Expect(output.String()).To(Equal("partial"))
			Expect(err).To(MatchError(ContainSubstring(sourceErr.Error())))
		})

		It("stops before the next chunk when the context is canceled", func() {
			ctx, cancel := context.WithCancel(context.Background())
			input := bytes.Repeat([]byte{1}, 2*storeAgentChunkSize)
			calls := 0

			written, err := decryptStream(ctx, io.Discard, bytes.NewReader(input), func([]byte) error {
				calls++
				cancel()

				return nil
			})

			Expect(calls).To(Equal(1))
			Expect(written).To(Equal(int64(storeAgentChunkSize)))
			Expect(err).To(MatchError(ContainSubstring(context.Canceled.Error())))
		})

		It("returns decryptor errors without writing the failed chunk", func() {
			decryptErr := errors.New("decrypt failed")
			var output bytes.Buffer

			written, err := decryptStream(context.Background(), &output, bytes.NewReader([]byte("encrypted")), func([]byte) error {
				return decryptErr
			})

			Expect(written).To(BeZero())
			Expect(output.Len()).To(BeZero())
			Expect(err).To(MatchError(decryptErr))
		})

		It("reports short writes", func() {
			written, err := decryptStream(context.Background(), shortWriter{}, bytes.NewReader([]byte("encrypted")), func([]byte) error {
				return nil
			})

			Expect(written).To(Equal(int64(1)))
			Expect(err).To(MatchError(ContainSubstring(io.ErrShortWrite.Error())))
		})
	})

	It("closes the global context and machine idempotently", func() {
		machine := newGinkgoServiceMachine(shimOptions{})
		var closedContext uint64
		closeEntry, err := machine.services.addFunction("test.storeagent.close", func() error {
			value, argumentErr := machine.services.argument(0)
			if argumentErr != nil {
				return argumentErr
			}

			closedContext = value

			return machine.services.setResult(0)
		})
		Expect(err).NotTo(HaveOccurred())

		agent := &StoreAgent{guest: machine, global: 0x1234, session: 0x5678, closeEntry: closeEntry, hasMaterial: true}
		agent.packageKey[0] = 0xaa
		agent.packageIV[0] = 0xbb
		key, iv, err := agent.PackageDecryptionMaterial()
		Expect(err).NotTo(HaveOccurred())
		Expect(key[0]).To(Equal(byte(0xaa)))
		Expect(iv[0]).To(Equal(byte(0xbb)))
		Expect(agent.Close()).To(Succeed())
		Expect(closedContext).To(Equal(uint64(0x1234)))
		Expect(agent.global).To(BeZero())
		Expect(agent.session).To(BeZero())
		Expect(agent.guest).To(BeNil())
		Expect(agent.packageKey).To(BeZero())
		Expect(agent.packageIV).To(BeZero())
		Expect(agent.hasMaterial).To(BeFalse())
		Expect(agent.Close()).To(Succeed())
	})
})

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

type shortWriter struct{}

func (shortWriter) Write([]byte) (int, error) {
	return 1, nil
}

func newGinkgoServiceMachine(options shimOptions) *Machine {
	engine, err := unicorn.New(context.Background())
	Expect(err).NotTo(HaveOccurred())

	for _, region := range []struct {
		address uint64
		size    uint64
	}{
		{returnAddress, pageSize},
		{scratchBase, scratchSize},
		{heapBase, heapSize},
		{stackBase, stackSize},
	} {
		Expect(engine.MemMap(region.address, region.size)).To(Succeed())
	}

	Expect(engine.MemWrite(returnAddress, []byte{0x00, 0x00, 0x20, 0xd4})).To(Succeed())

	services, err := newShimsWithOptions(engine, map[string]uint64{}, nil, options)
	Expect(err).NotTo(HaveOccurred())

	machine := &Machine{engine: engine, services: services}

	DeferCleanup(func() {
		Expect(machine.Close()).To(Succeed())
	})

	return machine
}
