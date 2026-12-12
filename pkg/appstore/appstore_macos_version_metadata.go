package appstore

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	gohttp "net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/blacktop/go-macho/pkg/xar"
)

const (
	xarHeaderMagic         = 0x78617221 // "xar!"
	xarMinHeaderSize       = 28
	maxMacMetadataTOCBytes = 16 << 20
	maxMacPackageInfoBytes = 4 << 20
)

var errMacMetadataComplete = errors.New("macOS metadata extracted")

func (t *appstore) readVersionMetadataFromMacPackage(ctx context.Context, item downloadItemResult, hardwareID []byte, bundleID string) (versionMetadata, error) {
	if bundleID == "" {
		bundleID = downloadMetadataString(item.Metadata, "softwareVersionBundleId")
	}

	// Older device-based downloads omit dpInfo but include a small, readable
	// preflight archive containing the selected build's installer metadata.
	preflight := !hasMacDPInfo(item.Sinfs) && item.PreflightPackageURL != ""
	if !preflight {
		return t.readVersionMetadataFromMacPackageStream(ctx, item, hardwareID, bundleID)
	}

	directory, err := os.MkdirTemp("", "ipatool-version-metadata-*")
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to create metadata staging: %w", err)
	}

	defer os.RemoveAll(directory)

	destination := filepath.Join(directory, "app.pkg")
	if err := t.downloadFile(ctx, item.PreflightPackageURL, destination, nil); err != nil {
		return versionMetadata{}, fmt.Errorf("failed to download Mac preflight package: %w", err)
	}

	archive, err := xar.Open(destination)
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to open Mac package: %w", err)
	}

	defer archive.Close()

	return macPreflightVersionMetadata(&archive.Reader, bundleID)
}

// readVersionMetadataFromMacPackageStream streams and FairPlay-decrypts an
// encrypted macOS .pkg in a single pass without writing the package to disk.
// Only the XAR header, compressed TOC, and PackageInfo slices are retained in
// memory; Payload bytes are discarded on the fly and the HTTP stream is
// canceled as soon as the last PackageInfo byte has been decrypted.
func (t *appstore) readVersionMetadataFromMacPackageStream(ctx context.Context, item downloadItemResult, hardwareID []byte, bundleID string) (versionMetadata, error) {
	dpInfo, err := macDPInfo(item.Sinfs)
	if err != nil {
		return versionMetadata{}, err
	}

	if ctx == nil {
		ctx = context.Background()
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	req, err := t.httpClient.NewRequest(gohttp.MethodGet, item.URL, nil)
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to create macOS metadata request: %w", err)
	}

	req = req.WithContext(streamCtx)

	res, err := t.httpClient.Do(req)
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to stream macOS package: %w", err)
	}

	defer res.Body.Close()

	if res.StatusCode != gohttp.StatusOK {
		return versionMetadata{}, fmt.Errorf("failed to stream macOS package: unexpected status %d", res.StatusCode)
	}

	factory := t.macDecrypterFactory
	if factory == nil {
		factory = defaultMacPackageDecrypterFactory
	}

	decrypter, err := factory(streamCtx, append([]byte(nil), hardwareID...), append([]byte(nil), dpInfo...))
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to initialize macOS package decrypter: %w", err)
	}

	defer decrypter.Close()

	collector := &macXARStreamCollector{
		bundleID: bundleID,
		cancel:   cancelStream,
	}

	_, decryptErr := decrypter.Decrypt(streamCtx, collector, res.Body)

	if collector.done {
		return collector.metadata, collector.metaErr
	}

	if decryptErr != nil {
		return versionMetadata{}, fmt.Errorf("failed to decrypt macOS package: %w", decryptErr)
	}

	return collector.finish()
}

type byteSpan struct {
	start int64
	end   int64
	data  []byte
}

type sparseBufferReaderAt struct {
	spans []byteSpan
}

func (s *sparseBufferReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}

	end := off + int64(len(p))
	for _, span := range s.spans {
		if off >= span.start && end <= span.end {
			n := copy(p, span.data[off-span.start:])

			return n, nil
		}
	}

	return 0, io.ErrUnexpectedEOF
}

type macXARStreamCollector struct {
	bundleID  string
	cancel    context.CancelFunc
	pos       int64
	headerBuf []byte
	tocParsed bool
	spans     []byteSpan
	targetEnd int64
	done      bool
	metadata  versionMetadata
	metaErr   error
}

func (c *macXARStreamCollector) Write(p []byte) (int, error) {
	if c.done {
		return 0, errMacMetadataComplete
	}

	chunkStart := c.pos
	chunkEnd := c.pos + int64(len(p))
	c.pos = chunkEnd

	if !c.tocParsed {
		if int64(len(c.headerBuf))+int64(len(p)) > maxMacMetadataTOCBytes {
			c.done = true
			c.metaErr = errors.New("macOS package XAR TOC exceeds size limit")
			c.cancel()

			return 0, errMacMetadataComplete
		}

		c.headerBuf = append(c.headerBuf, p...)

		if len(c.headerBuf) >= xarMinHeaderSize {
			magic := binary.BigEndian.Uint32(c.headerBuf[0:4])
			if magic != xarHeaderMagic {
				c.done = true
				c.metaErr = errors.New("failed to open Mac package: invalid XAR magic")
				c.cancel()

				return 0, errMacMetadataComplete
			}

			hdrSize := uint64(binary.BigEndian.Uint16(c.headerBuf[4:6]))
			tocCompLen := binary.BigEndian.Uint64(c.headerBuf[8:16])
			heapOffset := hdrSize + tocCompLen

			if hdrSize < xarMinHeaderSize || heapOffset > maxMacMetadataTOCBytes {
				c.done = true
				c.metaErr = errors.New("macOS package XAR header exceeds size limit")
				c.cancel()

				return 0, errMacMetadataComplete
			}

			if uint64(len(c.headerBuf)) >= heapOffset {
				spans, targetEnd, err := macXARRequiredSpans(c.headerBuf[hdrSize:heapOffset], int64(heapOffset))
				if err != nil {
					c.done = true
					c.metaErr = fmt.Errorf("failed to parse Mac package TOC: %w", err)
					c.cancel()

					return 0, errMacMetadataComplete
				}

				c.tocParsed = true
				c.targetEnd = targetEnd
				c.spans = make([]byteSpan, 0, len(spans)+1)
				c.spans = append(c.spans, byteSpan{
					start: 0,
					end:   int64(heapOffset),
					data:  bytes.Clone(c.headerBuf[:heapOffset]),
				})

				for _, sp := range spans {
					sp.data = make([]byte, sp.end-sp.start)
					c.spans = append(c.spans, sp)
				}

				// Copy any bytes beyond heapOffset that were already received in headerBuf.
				c.captureRange(int64(heapOffset), int64(len(c.headerBuf)), c.headerBuf[heapOffset:])
				c.headerBuf = nil
			}
		}
	} else {
		c.captureRange(chunkStart, chunkEnd, p)
	}

	if c.tocParsed && c.pos >= c.targetEnd {
		c.metadata, c.metaErr = c.finish()
		c.done = true
		c.cancel()

		return 0, errMacMetadataComplete
	}

	return len(p), nil
}

func (c *macXARStreamCollector) captureRange(chunkStart, chunkEnd int64, data []byte) {
	for i := 1; i < len(c.spans); i++ {
		sp := &c.spans[i]
		ovStart := max(chunkStart, sp.start)
		ovEnd := min(chunkEnd, sp.end)

		if ovStart < ovEnd {
			copy(sp.data[ovStart-sp.start:ovEnd-sp.start], data[ovStart-chunkStart:ovEnd-chunkStart])
		}
	}
}

func (c *macXARStreamCollector) finish() (versionMetadata, error) {
	if !c.tocParsed {
		return versionMetadata{}, errors.New("failed to open Mac package: incomplete XAR archive")
	}

	reader := &sparseBufferReaderAt{spans: c.spans}

	archive, err := xar.NewReader(reader, c.pos)
	if err != nil {
		return versionMetadata{}, fmt.Errorf("failed to open Mac package: %w", err)
	}

	return macPackageVersionMetadata(archive, c.bundleID)
}

type xarTOCSpan struct {
	Offset int64 `xml:"offset"`
	Size   int64 `xml:"size"`
}

type xarTOCFile struct {
	Name string `xml:"name"`
	Data struct {
		Offset int64 `xml:"offset"`
		Length int64 `xml:"length"`
	} `xml:"data"`
	Files []xarTOCFile `xml:"file"`
}

type xarTOCRoot struct {
	Toc struct {
		Checksum  *xarTOCSpan  `xml:"checksum"`
		Signature *xarTOCSpan  `xml:"signature"`
		Files     []xarTOCFile `xml:"file"`
	} `xml:"toc"`
}

func macXARRequiredSpans(compressedTOC []byte, heapOffset int64) ([]byteSpan, int64, error) {
	zr, err := zlib.NewReader(bytes.NewReader(compressedTOC))
	if err != nil {
		return nil, 0, fmt.Errorf("open XAR TOC zlib reader: %w", err)
	}

	defer zr.Close()

	rawTOC, err := io.ReadAll(io.LimitReader(zr, maxMacMetadataTOCBytes))
	if err != nil {
		return nil, 0, fmt.Errorf("read XAR TOC: %w", err)
	}

	var root xarTOCRoot
	if err := xml.Unmarshal(rawTOC, &root); err != nil {
		return nil, 0, fmt.Errorf("decode XAR TOC XML: %w", err)
	}

	var spans []byteSpan

	targetEnd := heapOffset
	addSpan := func(offset, length int64) error {
		if offset < 0 || length <= 0 {
			return nil
		}

		if length > maxMacPackageInfoBytes {
			return errors.New("XAR metadata entry exceeds size limit")
		}

		start := heapOffset + offset
		end := start + length
		spans = append(spans, byteSpan{start: start, end: end})
		targetEnd = max(targetEnd, end)

		return nil
	}

	if root.Toc.Checksum != nil {
		if err := addSpan(root.Toc.Checksum.Offset, root.Toc.Checksum.Size); err != nil {
			return nil, 0, err
		}
	}

	if root.Toc.Signature != nil {
		if err := addSpan(root.Toc.Signature.Offset, root.Toc.Signature.Size); err != nil {
			return nil, 0, err
		}
	}

	var walk func(files []xarTOCFile) error
	walk = func(files []xarTOCFile) error {
		for _, f := range files {
			if path.Base(f.Name) == "PackageInfo" && f.Data.Length > 0 {
				if err := addSpan(f.Data.Offset, f.Data.Length); err != nil {
					return err
				}
			}

			if len(f.Files) > 0 {
				if err := walk(f.Files); err != nil {
					return err
				}
			}
		}

		return nil
	}

	if err := walk(root.Toc.Files); err != nil {
		return nil, 0, err
	}

	return spans, targetEnd, nil
}

func macPackageVersionMetadata(archive *xar.Reader, bundleID string) (versionMetadata, error) {
	var result *versionMetadata

	for _, file := range archive.Files {
		if path.Base(file.Name) != "PackageInfo" {
			continue
		}

		source, err := file.Open()
		if err != nil {
			return versionMetadata{}, fmt.Errorf("failed to open PackageInfo: %w", err)
		}

		data, readErr := io.ReadAll(source)
		closeErr := source.Close()

		if err := errors.Join(readErr, closeErr); err != nil {
			return versionMetadata{}, fmt.Errorf("failed to read PackageInfo: %w", err)
		}

		var info struct {
			Bundles []struct {
				ID      string `xml:"id,attr"`
				Version string `xml:"CFBundleShortVersionString,attr"`
			} `xml:"bundle"`
		}

		if err := xml.Unmarshal(data, &info); err != nil {
			return versionMetadata{}, fmt.Errorf("failed to parse PackageInfo: %w", err)
		}

		for _, bundle := range info.Bundles {
			if bundleID != "" && bundle.ID != bundleID {
				continue
			}

			version := strings.TrimSpace(bundle.Version)
			if version == "" {
				return versionMetadata{}, errors.New("macOS package does not contain a display version")
			}

			if result != nil {
				return versionMetadata{}, errors.New("macOS package contains multiple matching bundles")
			}
			// Like the IPA Info.plist timestamp fallback, use the selected build's
			// archived payload timestamp, not the API's app-level release date.
			var modified int64

			for _, payload := range archive.Files {
				if payload.Name == path.Join(path.Dir(file.Name), "Payload") {
					modified = payload.Info.Mtime

					break
				}
			}

			if modified <= 0 {
				return versionMetadata{}, errors.New("macOS package does not contain a payload timestamp")
			}

			result = &versionMetadata{DisplayVersion: version, ReleaseDate: time.Unix(modified, 0).UTC()}
		}
	}

	if result == nil {
		return versionMetadata{}, errors.New("macOS package does not contain metadata for the requested bundle")
	}

	return *result, nil
}
