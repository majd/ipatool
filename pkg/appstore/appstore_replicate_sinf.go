package appstore

import (
	"archive/zip"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/majd/ipatool/v2/pkg/util"
	"howett.net/plist"
)

type Sinf struct {
	ID     int64  `plist:"id,omitempty"`
	Data   []byte `plist:"sinf,omitempty"`
	DPInfo []byte `plist:"dpInfo,omitempty"`
}

type ReplicateSinfInput struct {
	Sinfs       []Sinf
	PackagePath string
}

func (t *appstore) ReplicateSinf(input ReplicateSinfInput) error {
	tmpPath := fmt.Sprintf("%s.tmp", input.PackagePath)
	if err := t.writeReplicatedZip(input, tmpPath); err != nil {
		return err
	}

	if err := t.os.Remove(input.PackagePath); err != nil {
		return fmt.Errorf("failed to remove original file: %w", err)
	}

	if err := t.os.Rename(tmpPath, input.PackagePath); err != nil {
		return fmt.Errorf("failed to rename replicated file: %w", err)
	}

	return nil
}

//nolint:nonamedreturns // Deferred cleanup must update the returned error.
func (t *appstore) writeReplicatedZip(input ReplicateSinfInput, tmpPath string) (err error) {
	zipReader, err := zip.OpenReader(input.PackagePath)
	if err != nil {
		return errors.New("failed to open zip reader")
	}

	defer func() {
		if closeErr := zipReader.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close zip reader", closeErr)
		}
	}()

	tmpFile, err := t.os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}

	defer func() {
		if closeErr := tmpFile.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close replicated file", closeErr)
		}
	}()

	tmpBuf := bufio.NewWriterSize(tmpFile, 256*1024)
	defer func() {
		if flushErr := tmpBuf.Flush(); flushErr != nil {
			err = joinCleanupError(err, "failed to flush replicated file", flushErr)
		}
	}()

	zipWriter := zip.NewWriter(tmpBuf)
	defer func() {
		if closeErr := zipWriter.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close zip writer", closeErr)
		}
	}()

	err = t.replicateZip(zipReader, zipWriter, input.PackagePath)
	if err != nil {
		return fmt.Errorf("failed to replicate zip: %w", err)
	}

	// Device-based downloads can omit sinfs even when the package has a
	// manifest. Preserve the archive rewrite, but only inject supplied data.
	if len(input.Sinfs) == 0 {
		return nil
	}

	return t.writeSinfs(zipReader, zipWriter, input.Sinfs)
}

func (t *appstore) writeSinfs(zipReader *zip.ReadCloser, zipWriter *zip.Writer, sinfs []Sinf) error {
	bundleName, err := t.readBundleName(zipReader)
	if err != nil {
		return fmt.Errorf("failed to read bundle name: %w", err)
	}

	manifest, err := t.readManifestPlist(zipReader)
	if err != nil {
		return fmt.Errorf("failed to read manifest plist: %w", err)
	}

	info, err := t.readInfoPlist(zipReader)
	if err != nil {
		return fmt.Errorf("failed to read info plist: %w", err)
	}

	if manifest != nil {
		err = t.replicateSinfFromManifest(*manifest, zipWriter, sinfs, bundleName)
	} else {
		err = t.replicateSinfFromInfo(*info, zipWriter, sinfs, bundleName)
	}

	if err != nil {
		return fmt.Errorf("failed to replicate sinf: %w", err)
	}

	return nil
}

func joinCleanupError(err error, message string, cleanupErr error) error {
	wrapped := fmt.Errorf("%s: %w", message, cleanupErr)
	if err == nil {
		return wrapped
	}

	return errors.Join(err, wrapped)
}

type packageManifest struct {
	SinfPaths []string `plist:"SinfPaths,omitempty"`
}

type packageInfo struct {
	BundleExecutable string `plist:"CFBundleExecutable,omitempty"`
}

func (*appstore) replicateSinfFromManifest(manifest packageManifest, zip *zip.Writer, sinfs []Sinf, bundleName string) error {
	zipped, err := util.Zip(sinfs, manifest.SinfPaths)
	if err != nil {
		return fmt.Errorf("failed to zip sinfs: %w", err)
	}

	for _, pair := range zipped {
		sp := fmt.Sprintf("Payload/%s.app/%s", bundleName, pair.Second)

		file, err := zip.Create(sp)
		if err != nil {
			return fmt.Errorf("failed to create file: %w", err)
		}

		_, err = file.Write(pair.First.Data)
		if err != nil {
			return fmt.Errorf("failed to write data: %w", err)
		}
	}

	return nil
}

func (t *appstore) replicateSinfFromInfo(info packageInfo, zip *zip.Writer, sinfs []Sinf, bundleName string) error {
	sp := fmt.Sprintf("Payload/%s.app/SC_Info/%s.sinf", bundleName, info.BundleExecutable)

	file, err := zip.Create(sp)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	_, err = file.Write(sinfs[0].Data)
	if err != nil {
		return fmt.Errorf("failed to write data: %w", err)
	}

	return nil
}

func (t *appstore) replicateZip(src *zip.ReadCloser, dst *zip.Writer, sourcePath string) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("failed to open zip headers: %w", err)
	}

	defer source.Close()

	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat zip: %w", err)
	}

	headers, err := newZIPLocalHeaders(source, info.Size())
	if err != nil {
		return fmt.Errorf("failed to read zip directory: %w", err)
	}

	copyBuf := make([]byte, 256*1024)

	for _, file := range src.File {
		srcFile, err := file.OpenRaw()
		if err != nil {
			return fmt.Errorf("failed to open file: %w", err)
		}

		header := file.FileHeader

		localExtra, err := headers.extra(file)
		if err != nil {
			return fmt.Errorf("failed to read local metadata for %q: %w", file.Name, err)
		}

		header.Extra = zipStoredExtra(&header, localExtra)
		// Frame deflated files with a trailing descriptor for streaming
		// installers, without changing their compressed data or timestamps.
		// Stored files need inline sizes because they have no stream terminator.
		if strings.HasSuffix(header.Name, "/") || header.Method == zip.Store {
			header.Flags &^= 0x8
		} else if header.Method == zip.Deflate {
			header.Flags |= 0x8
		}

		dstFile, err := dst.CreateRaw(&header)
		if err != nil {
			return fmt.Errorf("failed to create file: %w", err)
		}

		// CreateRaw writes the local header immediately and retains this pointer
		// for the central directory written by Close. Keep the two extras distinct.
		header.Extra = zipExtraWithoutZIP64(file.Extra)

		_, err = io.CopyBuffer(dstFile, srcFile, copyBuf)
		if err != nil {
			return fmt.Errorf("failed to copy file: %w", err)
		}
	}

	return nil
}

func (*appstore) readInfoPlist(reader *zip.ReadCloser) (*packageInfo, error) {
	for _, file := range reader.File {
		if strings.Contains(file.Name, ".app/Info.plist") {
			src, err := file.Open()
			if err != nil {
				return nil, fmt.Errorf("failed to open file: %w", err)
			}

			data := new(bytes.Buffer)
			_, err = io.Copy(data, src)

			if err != nil {
				return nil, fmt.Errorf("failed to copy data: %w", err)
			}

			var info packageInfo
			_, err = plist.Unmarshal(data.Bytes(), &info)

			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal data: %w", err)
			}

			return &info, nil
		}
	}

	return nil, nil
}

func (*appstore) readManifestPlist(reader *zip.ReadCloser) (*packageManifest, error) {
	for _, file := range reader.File {
		if strings.HasSuffix(file.Name, ".app/SC_Info/Manifest.plist") {
			src, err := file.Open()
			if err != nil {
				return nil, fmt.Errorf("failed to open file: %w", err)
			}

			data := new(bytes.Buffer)
			_, err = io.Copy(data, src)

			if err != nil {
				return nil, fmt.Errorf("failed to copy data: %w", err)
			}

			var manifest packageManifest

			_, err = plist.Unmarshal(data.Bytes(), &manifest)
			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal data: %w", err)
			}

			return &manifest, nil
		}
	}

	return nil, nil
}

func (*appstore) readBundleName(reader *zip.ReadCloser) (string, error) {
	var bundleName string

	for _, file := range reader.File {
		if strings.Contains(file.Name, ".app/Info.plist") && !strings.Contains(file.Name, "/Watch/") {
			bundleName = filepath.Base(strings.TrimSuffix(file.Name, ".app/Info.plist"))

			break
		}
	}

	if bundleName == "" {
		return "", errors.New("could not read bundle name")
	}

	return bundleName, nil
}
