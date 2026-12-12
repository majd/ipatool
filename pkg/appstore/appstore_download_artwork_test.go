package appstore

import (
	"archive/zip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/majd/ipatool/v2/pkg/util/operatingsystem"
)

func TestDownloadArtworkAndIncludeInIPA(t *testing.T) {
	requests := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.WriteString(w, "artwork bytes")
	}))
	defer server.Close()

	store := &appstore{httpClient: newDownloadTestClient(), os: operatingsystem.New()}
	for _, url := range []string{"", server.URL} {
		data, err := store.downloadArtwork(context.Background(), url)
		if err != nil {
			t.Fatal(err)
		}

		if url == "" && (len(data) != 0 || requests != 0) {
			t.Fatal("artwork was downloaded without a URL")
		}

		if url != "" && string(data) != "artwork bytes" {
			t.Fatal("artwork missing")
		}

		path := filepath.Join(t.TempDir(), "source.zip")

		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}

		writer := zip.NewWriter(file)
		if _, err := writer.Create("Payload/App.app/"); err != nil {
			t.Fatal(err)
		}

		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}

		if err := file.Close(); err != nil {
			t.Fatal(err)
		}

		if err := store.applyPatches(downloadItemResult{Metadata: map[string]interface{}{}}, Account{}, path, path+".ipa", data); err != nil {
			t.Fatal(err)
		}

		reader, err := zip.OpenReader(path + ".ipa")
		if err != nil {
			t.Fatal(err)
		}

		found := false

		for _, entry := range reader.File {
			if entry.Name != "iTunesArtwork" {
				continue
			}

			found = true

			r, err := entry.Open()
			if err != nil {
				t.Fatal(err)
			}

			actual, err := io.ReadAll(r)
			r.Close()

			if err != nil || string(actual) != "artwork bytes" {
				t.Fatalf("artwork = %q; %v", actual, err)
			}
		}

		reader.Close()

		if found != (url != "") {
			t.Fatal("incorrect artwork presence")
		}
	}
}

func TestDownloadArtworkRejectsFailedResponse(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	store := &appstore{httpClient: newDownloadTestClient()}
	if _, err := store.downloadArtwork(context.Background(), server.URL); err == nil {
		t.Fatal("accepted error page as artwork")
	}

	if data, err := store.downloadArtwork(context.Background(), ""); err != nil || len(data) != 0 {
		t.Fatal("missing artwork URL should be skipped")
	}
}

func TestApplyPatchesWithSinfsSinglePass(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.zip")

	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	writer := zip.NewWriter(file)
	if _, err := writer.Create("Payload/Demo.app/"); err != nil {
		t.Fatal(err)
	}

	infoWriter, err := writer.Create("Payload/Demo.app/Info.plist")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(infoWriter, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleExecutable</key><string>DemoBin</string></dict></plist>`); err != nil {
		t.Fatal(err)
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	store := &appstore{os: operatingsystem.New()}
	item := downloadItemResult{
		Metadata: map[string]interface{}{"bundleShortVersionString": "1.0"},
		Sinfs:    []Sinf{{ID: 1, Data: []byte("sinf-bytes")}},
	}

	dst := path + ".ipa"
	if err := store.applyPatchesWithSinfs(item, Account{Email: "user@example.com"}, path, dst, []byte("art"), true); err != nil {
		t.Fatal(err)
	}

	reader, err := zip.OpenReader(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	entries := make(map[string]string, len(reader.File))

	for _, entry := range reader.File {
		r, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}

		data, err := io.ReadAll(r)
		r.Close()

		if err != nil {
			t.Fatal(err)
		}

		entries[entry.Name] = string(data)
	}

	if entries["iTunesArtwork"] != "art" {
		t.Fatalf("iTunesArtwork = %q, want %q", entries["iTunesArtwork"], "art")
	}

	if _, ok := entries["iTunesMetadata.plist"]; !ok {
		t.Fatal("iTunesMetadata.plist missing")
	}

	if entries["Payload/Demo.app/SC_Info/DemoBin.sinf"] != "sinf-bytes" {
		t.Fatalf("sinf = %q, want %q", entries["Payload/Demo.app/SC_Info/DemoBin.sinf"], "sinf-bytes")
	}
}
