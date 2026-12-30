package appstore

import (
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	gohttp "net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/schollz/progressbar/v3"
	"howett.net/plist"
)

var (
	ErrLicenseRequired = errors.New("license is required")
)

type DownloadInput struct {
	Context           context.Context
	Account           Account
	App               App
	OutputPath        string
	Progress          *progressbar.ProgressBar
	ExternalVersionID string
	Platform          Platform
	// ApplySinfs injects returned sinfs during the initial IPA patch pass so
	// callers do not have to rewrite the entire archive a second time.
	ApplySinfs bool
}

type DownloadOutput struct {
	DestinationPath string
	Sinfs           []Sinf
	SinfsApplied    bool
}

func (t *appstore) Download(input DownloadInput) (DownloadOutput, error) {
	t.prewarmStoreAMD(input.Context)

	macAddr, err := t.machine.MacAddress()
	if err != nil {
		return DownloadOutput{}, fmt.Errorf("failed to get mac address: %w", err)
	}

	guid := strings.ReplaceAll(strings.ToUpper(macAddr), ":", "")

	var machineGUID []byte
	if input.Platform == PlatformMacOS {
		guid, machineGUID, err = machineIdentity(macAddr)
		if err != nil {
			return DownloadOutput{}, fmt.Errorf("failed to resolve machine identity: %w", err)
		}
	}

	externalVersionID := input.ExternalVersionID
	if externalVersionID == "" && (input.Platform == PlatformAppleTV || input.Platform == PlatformWatchOS || input.Platform == PlatformVisionOS) {
		externalVersionID, err = t.lookupLatestExternalVersionID(input.Account, input.App, input.Platform)
		// Delisted tvOS apps may have no catalog offer but still be available
		// for redownload. Validate the returned package's platform below.
		missingTVOffer := input.Platform == PlatformAppleTV &&
			(errors.Is(err, errPlatformAppNotFound) || errors.Is(err, errPlatformOffersNotFound))
		if err != nil && !missingTVOffer {
			return DownloadOutput{}, fmt.Errorf("failed to resolve platform version: %w", err)
		}
	}

	res, resolvedPlatform, err := t.sendDownloadProduct(input.Context, input.Account, input.App, guid, externalVersionID, input.Platform)
	if err != nil {
		return DownloadOutput{}, err
	}

	if res.Data.FailureType == FailureTypePasswordTokenExpired ||
		res.Data.FailureType == FailureTypeSignInRequired ||
		res.Data.FailureType == FailureTypeDeviceVerificationFailed ||
		res.Data.FailureType == FailureTypeLicenseAlreadyExists {
		return DownloadOutput{}, ErrPasswordTokenExpired
	}

	if res.Data.FailureType == FailureTypeLicenseNotFound {
		return DownloadOutput{}, ErrLicenseRequired
	}

	if res.Data.CustomerMessage != "" && (res.Data.FailureType != "" || len(res.Data.Items) == 0) {
		return DownloadOutput{}, NewErrorWithMetadata(fmt.Errorf("received error: %s", res.Data.CustomerMessage), res)
	}

	if res.Data.FailureType != "" {
		return DownloadOutput{}, NewErrorWithMetadata(fmt.Errorf("received error: %s", res.Data.FailureType), res)
	}

	if len(res.Data.Items) == 0 {
		return DownloadOutput{}, NewErrorWithMetadata(errors.New("invalid response"), res)
	}

	item := res.Data.Items[0]

	version := "unknown"

	// Read the version from the item metadata
	if itemVersion, ok := item.Metadata["bundleShortVersionString"]; ok {
		version = fmt.Sprintf("%v", itemVersion)
	}

	packagePlatform, err := downloadPackagePlatform(input.Platform, item)
	if err != nil {
		return DownloadOutput{}, err
	}

	destination, err := t.resolveDestinationPath(input.App, version, input.OutputPath, packagePlatform)
	if err != nil {
		return DownloadOutput{}, fmt.Errorf("failed to resolve destination path: %w", err)
	}

	if packagePlatform == PlatformMacOS {
		return t.downloadMacPackage(input.Context, item, destination, machineGUID, input.Progress)
	}

	tmpPath := fmt.Sprintf("%s.tmp", destination)

	var (
		artwork    []byte
		artworkErr error
		artworkCh  chan struct {
			data []byte
			err  error
		}
		cancelArtwork context.CancelFunc
	)

	if t.authBackend != nil && item.ArtworkURL != "" {
		baseCtx := input.Context
		if baseCtx == nil {
			baseCtx = context.Background()
		}

		var artCtx context.Context
		artCtx, cancelArtwork = context.WithCancel(baseCtx)
		artworkCh = make(chan struct {
			data []byte
			err  error
		}, 1)

		go func() {
			data, fetchErr := t.downloadArtwork(artCtx, item.ArtworkURL)
			artworkCh <- struct {
				data []byte
				err  error
			}{data: data, err: fetchErr}
		}()
	}

	abortArtwork := func() {
		if cancelArtwork != nil {
			cancelArtwork()
			<-artworkCh
		}
	}

	if err := t.downloadFile(input.Context, item.URL, tmpPath, input.Progress); err != nil {
		abortArtwork()

		return DownloadOutput{}, fmt.Errorf("failed to download file: %w", err)
	}

	if err := t.validatePackagePlatform(tmpPath, resolvedPlatform); err != nil {
		abortArtwork()

		if removeErr := t.os.Remove(tmpPath); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to remove invalid package: %w", removeErr))
		}

		return DownloadOutput{}, fmt.Errorf("failed to validate package platform: %w", err)
	}

	if artworkCh != nil {
		res := <-artworkCh

		cancelArtwork()

		artwork, artworkErr = res.data, res.err
	} else {
		artwork, artworkErr = t.downloadArtwork(input.Context, item.ArtworkURL)
	}

	if artworkErr != nil {
		return DownloadOutput{}, fmt.Errorf("failed to download artwork: %w", artworkErr)
	}

	item.Metadata = item.metadataForApp(input.App)
	if err := t.applyPatchesWithSinfs(item, input.Account, tmpPath, destination, artwork, input.ApplySinfs); err != nil {
		return DownloadOutput{}, fmt.Errorf("failed to apply patches: %w", err)
	}

	if err := t.os.Remove(tmpPath); err != nil {
		return DownloadOutput{}, fmt.Errorf("failed to remove file: %w", err)
	}

	return DownloadOutput{
		DestinationPath: destination,
		Sinfs:           item.Sinfs,
		SinfsApplied:    input.ApplySinfs,
	}, nil
}

type platformPackageInfo struct {
	SupportedPlatforms []string `plist:"CFBundleSupportedPlatforms,omitempty"`
}

func (*appstore) validatePackagePlatform(path string, platform Platform) error {
	var expectedPlatform string

	switch platform {
	case PlatformIPhone, PlatformIPad:
		expectedPlatform = "iPhoneOS"
	case PlatformAppleTV:
		expectedPlatform = "AppleTVOS"
	case PlatformWatchOS:
		expectedPlatform = "WatchOS"
	case PlatformVisionOS:
		expectedPlatform = "XROS"
	default:
		return nil
	}

	reader, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("failed to open zip reader: %w", err)
	}
	defer reader.Close()

	for _, file := range reader.File {
		if !isTopLevelAppInfoPlist(file.Name) {
			continue
		}

		infoFile, err := file.Open()
		if err != nil {
			return fmt.Errorf("failed to open info plist: %w", err)
		}

		data, readErr := io.ReadAll(infoFile)
		closeErr := infoFile.Close()

		if readErr != nil {
			return fmt.Errorf("failed to read info plist: %w", readErr)
		}

		if closeErr != nil {
			return fmt.Errorf("failed to close info plist: %w", closeErr)
		}

		var info platformPackageInfo

		_, err = plist.Unmarshal(data, &info)
		if err != nil {
			return fmt.Errorf("failed to decode info plist: %w", err)
		}

		// Legacy iOS apps may predate CFBundleSupportedPlatforms. Only a
		// missing declaration qualifies; an empty or conflicting one does not.
		if expectedPlatform == "iPhoneOS" && info.SupportedPlatforms == nil {
			return nil
		}

		for _, supportedPlatform := range info.SupportedPlatforms {
			if supportedPlatform == expectedPlatform {
				return nil
			}
		}
	}

	return fmt.Errorf("downloaded package does not declare %s support", expectedPlatform)
}

func isTopLevelAppInfoPlist(path string) bool {
	parts := strings.Split(path, "/")

	return len(parts) == 3 && parts[0] == "Payload" && strings.HasSuffix(parts[1], ".app") && parts[2] == "Info.plist"
}

type downloadItemResult struct {
	PreflightPackageURL string                 `plist:"preflightPackageURL,omitempty"`
	ArtworkURL          string                 `plist:"artworkURL,omitempty"`
	HashMD5             string                 `plist:"md5,omitempty"`
	URL                 string                 `plist:"URL,omitempty"`
	Sinfs               []Sinf                 `plist:"sinfs,omitempty"`
	PurchaseDate        any                    `plist:"purchaseDate,omitempty"`
	Metadata            map[string]interface{} `plist:"metadata,omitempty"`
}

type downloadResult struct {
	FailureType     string                 `plist:"failureType,omitempty"`
	CustomerMessage string                 `plist:"customerMessage,omitempty"`
	Dialog          map[string]interface{} `plist:"dialog,omitempty"`
	Metrics         map[string]interface{} `plist:"metrics,omitempty"`
	Items           []downloadItemResult   `plist:"songList,omitempty"`
}

func (t *appstore) downloadFile(ctx context.Context, src, dst string, progress *progressbar.ProgressBar) error {
	if ctx == nil {
		ctx = context.Background()
	}

	err := t.downloadFileAttempt(ctx, src, dst, progress, true, "")

	var parallelErr *parallelDownloadError
	if !errors.As(err, &parallelErr) || ctx.Err() != nil {
		return err
	}

	if fallbackErr := t.downloadFileAttempt(ctx, src, dst, progress, false, parallelErr.validator); fallbackErr != nil {
		return errors.Join(err, fmt.Errorf("single-connection fallback failed: %w", fallbackErr))
	}

	return nil
}

//nolint:nonamedreturns // Deferred close errors must propagate to callers.
func (t *appstore) downloadFileAttempt(ctx context.Context, src, dst string, progress *progressbar.ProgressBar, parallel bool, validator string) (err error) {
	req, err := t.httpClient.NewRequest("GET", src, nil)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Staged ranges are expendable; only the contiguous destination is resumed.
	if err := os.RemoveAll(downloadPartsPath(dst)); err != nil {
		return fmt.Errorf("failed to remove stale download parts: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if req != nil {
		req = req.WithContext(ctx)
		req.Header.Set("Accept-Encoding", "identity")

		if validator != "" {
			req.Header.Set("If-Range", validator)
		}
	}

	file, err := t.os.OpenFile(dst, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}

	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close downloaded file", closeErr)
		}
	}()

	stat, err := t.os.Stat(dst)
	if err != nil {
		return fmt.Errorf("failed to get file info: %w", err)
	}

	if req != nil && stat != nil {
		req.Header.Add("range", fmt.Sprintf("bytes=%d-", stat.Size()))
	}

	res, err := t.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer res.Body.Close()

	offset, remaining, total, complete, err := downloadResponseRange(res, stat.Size())
	if err != nil {
		return err
	}

	if complete {
		return nil
	}

	if res.StatusCode == gohttp.StatusOK {
		if err := file.Truncate(0); err != nil {
			return fmt.Errorf("failed to restart download: %w", err)
		}
	}

	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("can not seek file: %w", err)
	}

	var writer io.Writer = file

	if progress != nil {
		progress.ChangeMax64(total)

		if err := progress.Set64(offset); err != nil {
			return fmt.Errorf("can not set bar progress: %w", err)
		}

		writer = io.MultiWriter(file, progress)
	}

	// Combining responses requires a strong validator to keep all ranges on
	// the same representation. Servers without one retain the single stream.
	if parallel && res.StatusCode == gohttp.StatusPartialContent &&
		remaining == total-offset && remaining >= parallelDownloadThreshold && downloadValidator(res) != "" {
		if err := t.downloadFileParallel(ctx, cancel, src, dst, file, writer, res, offset, total, progress); err != nil {
			return &parallelDownloadError{err: err, validator: downloadValidator(res)}
		}

		return nil
	}

	var body io.Reader = res.Body
	if remaining >= 0 {
		body = io.LimitReader(body, remaining)
	}

	written, err := io.Copy(writer, body)
	if err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	if remaining >= 0 && written != remaining || total >= 0 && offset+written != total {
		return fmt.Errorf("download is incomplete: %w", io.ErrUnexpectedEOF)
	}

	return nil
}

func fileName(app App, version string) string {
	return packageFileName(app, version, "")
}

func packageFileName(app App, version string, platform Platform) string {
	var parts []string

	if app.BundleID != "" {
		parts = append(parts, app.BundleID)
	}

	if app.ID != 0 {
		parts = append(parts, strconv.FormatInt(app.ID, 10))
	}

	if version != "" {
		parts = append(parts, version)
	}

	extension := "ipa"
	if platform == PlatformMacOS {
		extension = "pkg"
	}

	return fmt.Sprintf("%s.%s", strings.Join(parts, "_"), extension)
}

func (t *appstore) resolveDestinationPath(app App, version string, path string, platform Platform) (string, error) {
	file := packageFileName(app, version, platform)

	if path == "" {
		workdir, err := t.os.Getwd()
		if err != nil {
			return "", fmt.Errorf("failed to get current directory: %w", err)
		}

		return fmt.Sprintf("%s/%s", workdir, file), nil
	}

	isDir, err := t.isDirectory(path)
	if err != nil {
		return "", fmt.Errorf("failed to determine whether path is a directory: %w", err)
	}

	if isDir {
		return filepath.Join(path, file), nil
	}

	return path, nil
}

func (t *appstore) isDirectory(path string) (bool, error) {
	info, err := t.os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to read file metadata: %w", err)
	}

	if info == nil {
		return false, nil
	}

	return info.IsDir(), nil
}

func (t *appstore) applyPatches(item downloadItemResult, acc Account, src, dst string, artwork []byte) error {
	return t.applyPatchesWithSinfs(item, acc, src, dst, artwork, false)
}

//nolint:nonamedreturns // Deferred close errors must propagate to callers.
func (t *appstore) applyPatchesWithSinfs(item downloadItemResult, acc Account, src, dst string, artwork []byte, applySinfs bool) (err error) {
	srcZip, err := zip.OpenReader(src)
	if err != nil {
		return fmt.Errorf("failed to open zip reader: %w", err)
	}
	defer srcZip.Close()

	dstFile, err := t.os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}

	defer func() {
		if closeErr := dstFile.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close patched file", closeErr)
		}
	}()

	dstBuf := bufio.NewWriterSize(dstFile, 256*1024)
	defer func() {
		if flushErr := dstBuf.Flush(); flushErr != nil {
			err = joinCleanupError(err, "failed to flush patched file", flushErr)
		}
	}()

	dstZip := zip.NewWriter(dstBuf)
	defer func() {
		if closeErr := dstZip.Close(); closeErr != nil {
			err = joinCleanupError(err, "failed to close zip writer", closeErr)
		}
	}()

	err = t.replicateZip(srcZip, dstZip, src)
	if err != nil {
		return fmt.Errorf("failed to replicate zip: %w", err)
	}

	if len(artwork) != 0 {
		file, err := dstZip.Create("iTunesArtwork")
		if err != nil {
			return fmt.Errorf("failed to create artwork: %w", err)
		}

		if _, err := file.Write(artwork); err != nil {
			return fmt.Errorf("failed to write artwork: %w", err)
		}
	}

	err = t.writeMetadata(item.Metadata, acc, dstZip)
	if err != nil {
		return fmt.Errorf("failed to write metadata: %w", err)
	}

	if applySinfs && len(item.Sinfs) > 0 {
		if err := t.writeSinfs(srcZip, dstZip, item.Sinfs); err != nil {
			return err
		}
	}

	return nil
}

func (t *appstore) writeMetadata(metadata map[string]interface{}, acc Account, zip *zip.Writer) error {
	metadataFile, err := zip.Create("iTunesMetadata.plist")
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}

	data, err := plist.Marshal(metadataWithAccount(metadata, acc), plist.BinaryFormat)
	if err != nil {
		return fmt.Errorf("failed to marshal data: %w", err)
	}

	_, err = metadataFile.Write(data)
	if err != nil {
		return fmt.Errorf("failed to write data: %w", err)
	}

	return nil
}
