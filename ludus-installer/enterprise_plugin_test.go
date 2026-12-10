package main

import (
	"archive/zip"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func pluginPackageFixture(t *testing.T, entries map[string]string) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "plugin.zip")
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	for name, content := range entries {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return filename
}

func pluginManifestFixture(id string) string {
	return `{"schemaVersion":1,"protocolVersion":1,"id":"` + id + `","name":"Fixture","version":"1.2.3","level":"system","runAs":"root","executable":"plugin","vmHooks":{}}`
}

func TestEnterprisePackageAcceptsOnlyTheEnterpriseLayout(t *testing.T) {
	manifest := pluginManifestFixture
	valid := map[string]string{"plugin.json": manifest("ludus-enterprise"), "plugin": "#!/bin/sh\n", "ui/index.html": "<html></html>"}
	if err := validatePluginPackage(pluginPackageFixture(t, valid), enterprisePluginID); err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string]map[string]string{
		"missing executable": {"plugin.json": manifest("ludus-enterprise")},
		"missing manifest":   {"plugin": "#!/bin/sh\n"},
		"other plugin":       {"plugin.json": manifest("ludus-other"), "plugin": "#!/bin/sh\n"},
		"unexpected entry":   {"plugin.json": manifest("ludus-enterprise"), "plugin": "#!/bin/sh\n", "../plugin": "x"},
		"legacy Go plugin":   {"ludus-enterprise.plugin": "binary"},
		"malformed manifest": {"plugin.json": `{"id":"ludus-enterprise"}`, "plugin": "#!/bin/sh\n"},
	} {
		if err := validatePluginPackage(pluginPackageFixture(t, entries), enterprisePluginID); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	notZip := filepath.Join(t.TempDir(), "ludus-enterprise.plugin")
	if err := os.WriteFile(notZip, []byte("legacy executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validatePluginPackage(notZip, enterprisePluginID); err == nil {
		t.Error("accepted a bare executable instead of a package ZIP")
	}
}

func TestPluginReleaseDownloadVerifiesTheSignedLatestRelease(t *testing.T) {
	trusted, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, forger, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.ReadFile(pluginPackageFixture(t, map[string]string{"plugin.json": pluginManifestFixture(antisandboxPluginID), "plugin": "#!/bin/sh\n"}))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum512(archive)
	sign := func(key ed25519.PrivateKey, context string) string {
		signature, err := key.Sign(nil, digest[:], &ed25519.Options{Hash: crypto.SHA512, Context: context})
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawStdEncoding.EncodeToString(signature)
	}
	for _, test := range []struct {
		name, signature string
		packaged, ok    bool
		channel, want   string
	}{
		{"signed with the package", sign(signer, antisandboxPlugin.packageID), true, true, "stable", "plugin-new"},
		{"signed with the product", sign(signer, keygenProductLudus), true, true, "stable", "plugin-new"},
		{"forged signature", sign(forger, antisandboxPlugin.packageID), true, false, "stable", ""},
		{"other package's signature", sign(signer, enterprisePlugin.packageID), true, false, "stable", ""},
		{"only legacy Go plugin releases", sign(signer, antisandboxPlugin.packageID), false, false, "stable", ""},
		{"beta build", sign(signer, antisandboxPlugin.packageID), true, true, "beta", "plugin-beta"},
	} {
		t.Run(test.name, func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()
			api := func(pattern string, handler func(http.ResponseWriter, *http.Request)) {
				mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "License key" {
						t.Errorf("%s: authorization %q", r.URL.Path, r.Header.Get("Authorization"))
					}
					handler(w, r)
				})
			}
			document := func(w http.ResponseWriter, status int, data any, next any) {
				w.WriteHeader(status)
				json.NewEncoder(w).Encode(map[string]any{"data": data, "links": map[string]any{"next": next}})
			}
			release := func(id, version string) map[string]any {
				return map[string]any{"id": id, "attributes": map[string]string{"version": version}}
			}
			artifact := func(filename, release string) map[string]any {
				return map[string]any{"attributes": map[string]string{"filename": filename}, "relationships": map[string]any{"release": map[string]any{"data": map[string]string{"id": release}}}}
			}
			// The package also holds a newer-versioned legacy Go plugin release.
			// Like Keygen, the beta channel also lists stable releases.
			api("GET /releases", func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if q.Get("package") != antisandboxPlugin.packageID || q.Get("product") != keygenProductLudus || q.Get("channel") != test.channel || q.Get("status") != "PUBLISHED" {
					t.Errorf("release query %s", r.URL.RawQuery)
				}
				if q.Get("page[number]") == "1" {
					document(w, http.StatusOK, []any{release("legacy", "2.3.11"), release("plugin-mid", "1.2.0")}, "/releases?page[number]=2")
					return
				}
				releases := []any{release("plugin-new", "1.10.0"), release("plugin-old", "0.21.0")}
				if test.channel == "beta" {
					releases = append(releases, release("plugin-beta", "1.11.0-beta.1"))
				}
				document(w, http.StatusOK, releases, nil)
			})
			api("GET /artifacts", func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query(); q.Get("filetype") != "zip" || q.Get("channel") != test.channel {
					t.Errorf("artifact query %s", r.URL.RawQuery)
				}
				artifacts := []any{artifact("ludus-antisandbox_9.9.9.zip", "another-package"), artifact("ludus-antisandbox-docs.zip", "plugin-new")}
				if test.packaged {
					artifacts = append(artifacts, artifact("ludus-antisandbox_1.2.0.zip", "plugin-mid"), artifact("ludus-antisandbox_1.10.0.zip", "plugin-new"), artifact("ludus-antisandbox_0.21.0.zip", "plugin-old"))
				}
				if test.channel == "beta" {
					artifacts = append(artifacts, artifact("ludus-antisandbox_1.11.0-beta.1.zip", "plugin-beta"))
				}
				document(w, http.StatusOK, artifacts, nil)
			})
			var downloaded string
			signed := func(release string) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					downloaded = release
					w.Header().Set("Location", server.URL+"/storage")
					document(w, http.StatusSeeOther, map[string]any{"attributes": map[string]string{"signature": test.signature}}, nil)
				}
			}
			api("GET /releases/plugin-new/artifacts/ludus-antisandbox_1.10.0.zip", signed("plugin-new"))
			api("GET /releases/plugin-beta/artifacts/ludus-antisandbox_1.11.0-beta.1.zip", signed("plugin-beta"))
			mux.HandleFunc("GET /storage", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("sent the license key to artifact storage")
				}
				w.Write(archive)
			})
			destination := filepath.Join(t.TempDir(), "ludus-antisandbox.zip")
			releases := pluginReleases{api: server.URL, licenseKey: "key", channel: test.channel, publicKey: trusted}
			err := releases.download(context.Background(), antisandboxPlugin, destination)
			if test.ok && err != nil {
				t.Fatal(err)
			}
			if !test.ok && err == nil {
				t.Fatal("accepted a missing or unverified plugin package")
			}
			if test.ok && downloaded != test.want {
				t.Fatalf("downloaded %q, want %q", downloaded, test.want)
			}
		})
	}
}

func TestDeactivateMachineReleasesOnlyTheLicensesActivation(t *testing.T) {
	for _, test := range []struct {
		name            string
		status          int
		released, fails bool
	}{
		{"activated", http.StatusNoContent, true, false},
		{"not activated", http.StatusNotFound, false, false},
		{"license may not manage machines", http.StatusForbidden, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.URL.Path != "/machines/0123abcd" || r.Header.Get("Authorization") != "License key" {
					t.Errorf("%s %s authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
				}
				w.WriteHeader(test.status)
				if test.status == http.StatusForbidden {
					json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]string{"title": "Access denied", "detail": "protected"}}})
				}
			}))
			defer server.Close()
			released, err := pluginReleases{api: server.URL, licenseKey: "key"}.deactivateMachine(context.Background(), server.Client(), "0123abcd")
			if released != test.released || (err != nil) != test.fails {
				t.Fatalf("released %v, error %v", released, err)
			}
		})
	}
}
