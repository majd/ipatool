// Package profile loads the precomputed Store profile compiled into the program.
package profile

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// Data contains immutable metadata, initialized guest pages, and the plugin image.
type Data struct {
	Metadata, Pages, Plugin []byte
	MetadataDigest          [sha256.Size]byte
}

type artifact struct {
	Name, SHA256, Encoded string
	Size                  int
}

type loader struct {
	gate      chan struct{}
	installed *Data
	decode    func(context.Context) (Data, error)
}

var defaultLoader = loader{gate: make(chan struct{}, 1), decode: decodeGenerated}

// Load decodes the committed profile once per process. It performs no file access,
// downloads, or metadata generation.
func Load(ctx context.Context) (Data, error) { return defaultLoader.load(ctx) }

func (l *loader) load(ctx context.Context) (Data, error) {
	if ctx == nil {
		return Data{}, errors.New("store profile context is nil")
	}

	select {
	case l.gate <- struct{}{}:
	case <-ctx.Done():
		return Data{}, fmt.Errorf("load Store profile: %w", ctx.Err())
	}

	defer func() { <-l.gate }()

	if err := ctx.Err(); err != nil {
		return Data{}, fmt.Errorf("load Store profile: %w", err)
	}

	if l.installed != nil {
		return *l.installed, nil
	}

	data, err := l.decode(ctx)
	if err != nil {
		return Data{}, err
	}

	if err := ctx.Err(); err != nil {
		return Data{}, fmt.Errorf("load Store profile: %w", err)
	}

	l.installed = &data

	return data, nil
}

func decodeGenerated(ctx context.Context) (Data, error) {
	var (
		metadata, pages, plugin    []byte
		metaDigest                 [sha256.Size]byte
		metaErr, pagesErr, plugErr error
		wg                         sync.WaitGroup
	)

	wg.Add(3)

	go func() {
		defer wg.Done()

		metadata, metaDigest, metaErr = decodeArtifactWithDigest(ctx, generatedMetadata, 128<<20)
	}()

	go func() {
		defer wg.Done()

		pages, _, pagesErr = decodeArtifactWithDigest(ctx, generatedPages, 256<<20)
	}()

	go func() {
		defer wg.Done()

		plugin, _, plugErr = decodeArtifactWithDigest(ctx, generatedPlugin, 64<<20)
	}()

	wg.Wait()

	if metaErr != nil {
		return Data{}, metaErr
	}

	if pagesErr != nil {
		return Data{}, pagesErr
	}

	if plugErr != nil {
		return Data{}, plugErr
	}

	result := Data{Metadata: metadata, Pages: pages, Plugin: plugin, MetadataDigest: metaDigest}
	if len(result.Metadata) == 0 || len(result.Pages) == 0 || len(result.Pages)%4096 != 0 || len(result.Plugin) == 0 {
		return Data{}, errors.New("incomplete compiled Store profile")
	}

	return result, nil
}

// decodeArtifact bounds decompression by the committed size and checks the raw
// digest in addition to the compressed frame's checksum.
func decodeArtifact(ctx context.Context, item artifact, limit int) ([]byte, error) {
	data, _, err := decodeArtifactWithDigest(ctx, item, limit)

	return data, err
}

func decodeArtifactWithDigest(ctx context.Context, item artifact, limit int) ([]byte, [sha256.Size]byte, error) {
	var zero [sha256.Size]byte

	if item.Size <= 0 || item.Size > limit {
		return nil, zero, fmt.Errorf("invalid compiled %s size", item.Name)
	}

	if err := ctx.Err(); err != nil {
		return nil, zero, fmt.Errorf("read compiled Store profile: %w", err)
	}

	compressed, err := base64.StdEncoding.DecodeString(item.Encoded)
	if err != nil {
		return nil, zero, fmt.Errorf("decode compiled %s: %w", item.Name, err)
	}

	if err := ctx.Err(); err != nil {
		return nil, zero, fmt.Errorf("read compiled Store profile: %w", err)
	}

	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(limit)))
	if err != nil {
		return nil, zero, fmt.Errorf("open compiled %s: %w", item.Name, err)
	}

	defer decoder.Close()

	data, err := decoder.DecodeAll(compressed, make([]byte, 0, item.Size))
	if err != nil {
		return nil, zero, fmt.Errorf("decode compiled %s: %w", item.Name, err)
	}

	if len(data) != item.Size {
		return nil, zero, fmt.Errorf("compiled %s has an invalid decoded size", item.Name)
	}

	digest := sha256.Sum256(data)
	if fmt.Sprintf("%x", digest) != item.SHA256 {
		return nil, zero, fmt.Errorf("compiled %s failed integrity verification", item.Name)
	}

	return data, digest, nil
}

func validateData(data Data) error {
	var metadata struct {
		UUID, PluginUUID string
		Pages            []struct{ Address, Offset uint64 }
	}

	if err := json.Unmarshal(data.Metadata, &metadata); err != nil {
		return fmt.Errorf("decode Store metadata: %w", err)
	}

	if metadata.UUID != generatedFrameworkUUID || metadata.PluginUUID != generatedPluginUUID {
		return errors.New("compiled Store profile uses unexpected Apple images")
	}

	if len(metadata.Pages) == 0 || len(metadata.Pages) != len(data.Pages)/4096 || len(data.Pages)%4096 != 0 || len(data.Plugin) == 0 {
		return errors.New("incomplete compiled Store profile")
	}

	for i, page := range metadata.Pages {
		if page.Address%4096 != 0 || page.Offset != uint64(i)*4096 {
			return errors.New("invalid Store page index")
		}
	}

	return nil
}
