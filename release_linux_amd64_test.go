//go:build release

package main

import (
	"debug/buildinfo"
	"os"
	"os/exec"
	"runtime/debug"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestRelease(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Linux amd64 release")
}

var _ = Describe("Linux amd64 binary", func() {
	It("targets baseline x86-64 in both Go and native code", func() {
		binary := os.Getenv("IPATOOL_BINARY")
		Expect(binary).NotTo(BeEmpty())

		info, err := buildinfo.ReadFile(binary)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Settings).To(ContainElement(debug.BuildSetting{Key: "GOAMD64", Value: "v1"}))

		// The native linker can raise the ELF ISA requirement even with GOAMD64=v1.
		cmd := exec.Command("readelf", "--notes", binary)
		cmd.Env = []string{"LC_ALL=C"}
		notes, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(notes))
		Expect(string(notes)).NotTo(MatchRegexp(`x86 ISA needed:.*x86-64-v`))
	})
})
