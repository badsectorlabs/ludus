package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gitlab.com/badsectorlabs/ludus/ludus-plugin-sdk/protocol"
	"golang.org/x/mod/semver"
)

const pluginStore = "/opt/ludus/plugins"
const enterprisePluginID = "ludus-enterprise"
const enterprisePluginDir = pluginStore + "/" + enterprisePluginID
const antisandboxPluginID = "ludus-antisandbox"

// A plugin package ZIP holds exactly these entries; nothing else is copied
// into the root-owned plugin store.
var pluginPackageModes = map[string]os.FileMode{
	protocol.ManifestFile:   0o644,
	protocol.ExecutableFile: 0o755,
	"ui/index.html":         0o644,
}

// pluginApprovalFile marks a package in the plugin store as installed by the
// license flow; it matches ludus-api's pluginApproval (plugin_packages.go).
// Without it Ludus treats the package as placed by root (source server): the
// license does not gate it, and administrators cannot uninstall or update it.
const pluginApprovalFile = "approval.json"

type pluginApproval struct {
	Source protocol.Source `json:"source"`
	SHA256 string          `json:"sha256"`
	Level  protocol.Level  `json:"level"`
	RunAs  protocol.RunAs  `json:"runAs"`
}

// licensedApproval returns the approval.json the license flow writes for a
// package with manifest and the executable at the given path.
func licensedApproval(manifest protocol.Manifest, executable string) ([]byte, error) {
	file, err := os.Open(executable)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return nil, err
	}
	approval, err := json.MarshalIndent(pluginApproval{Source: protocol.SourceLicensed, SHA256: hex.EncodeToString(hash.Sum(nil)), Level: manifest.Level, RunAs: manifest.RunAs}, "", "  ")
	return append(approval, '\n'), err
}

// readPluginPackage validates the package ZIP of plugin id and returns its
// entries in archive order and its manifest. Executable payloads are never
// run here.
func readPluginPackage(archive, id string) (*zip.ReadCloser, protocol.Manifest, error) {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return nil, protocol.Manifest{}, fmt.Errorf("open %s plugin package: %w", id, err)
	}
	fail := func(err error) (*zip.ReadCloser, protocol.Manifest, error) {
		reader.Close()
		return nil, protocol.Manifest{}, err
	}
	var names []string
	var manifest []byte
	for _, file := range reader.File {
		if _, ok := pluginPackageModes[file.Name]; !ok || slices.Contains(names, file.Name) || !file.Mode().IsRegular() {
			return fail(fmt.Errorf("invalid %s plugin package entry: %q", id, file.Name))
		}
		names = append(names, file.Name)
		if file.Name == protocol.ManifestFile {
			body, err := file.Open()
			if err != nil {
				return fail(err)
			}
			manifest, err = io.ReadAll(io.LimitReader(body, 1<<20))
			body.Close()
			if err != nil {
				return fail(err)
			}
		}
	}
	if manifest == nil || !slices.Contains(names, protocol.ExecutableFile) {
		return fail(fmt.Errorf("the %s plugin package requires plugin.json and plugin", id))
	}
	parsed, err := protocol.ParseManifest(manifest)
	if err != nil {
		return fail(fmt.Errorf("validate %s plugin package: %w", id, err))
	}
	if parsed.ID != id || parsed.Executable == "" {
		return fail(fmt.Errorf("unexpected plugin package identity %q, want %q", parsed.ID, id))
	}
	return reader, parsed, nil
}

func validatePluginPackage(archive, id string) error {
	reader, _, err := readPluginPackage(archive, id)
	if err != nil {
		return err
	}
	return reader.Close()
}

// installGuestPluginPackage extracts the package on the host and replaces the
// guest's root-owned package directory with it, as a licensed package like
// one the license flow installs from the official catalog. Both services are
// stopped.
func installGuestPluginPackage(ctx context.Context, vmid int, id, archive string) error {
	reader, manifest, err := readPluginPackage(archive, id)
	if err != nil {
		return err
	}
	defer reader.Close()
	local, err := os.MkdirTemp(filepath.Dir(archive), id+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(local)
	directory := path.Join(pluginStore, id)
	stage := path.Join(pluginStore, "."+id+".install")
	if err := guestRun(ctx, vmid, "install", "-d", "-m", "0755", "-o", "0", "-g", "0", pluginStore); err != nil {
		return err
	}
	if err := guestRun(ctx, vmid, "rm", "-rf", stage); err != nil {
		return err
	}
	for index, file := range reader.File {
		source := filepath.Join(local, strconv.Itoa(index))
		if err := extractZipEntry(file, source); err != nil {
			return err
		}
		if file.Name == protocol.ExecutableFile {
			approval, err := licensedApproval(manifest, source)
			if err != nil {
				return err
			}
			if err := writeAtomic(filepath.Join(local, pluginApprovalFile), bytes.NewReader(approval), 0o600); err != nil {
				return err
			}
		}
		destination := path.Join(stage, file.Name)
		if err := guestRun(ctx, vmid, "install", "-d", "-m", "0755", "-o", "0", "-g", "0", path.Dir(destination)); err != nil {
			return err
		}
		mode := "0" + strconv.FormatUint(uint64(pluginPackageModes[file.Name]), 8)
		if err := pushGuestFile(ctx, vmid, source, destination, mode, "0", "0"); err != nil {
			return err
		}
	}
	// readPluginPackage requires the executable, so the approval exists.
	if err := pushGuestFile(ctx, vmid, filepath.Join(local, pluginApprovalFile), path.Join(stage, pluginApprovalFile), "0644", "0", "0"); err != nil {
		return err
	}
	if err := guestRun(ctx, vmid, "rm", "-rf", directory); err != nil {
		return err
	}
	return guestRun(ctx, vmid, "mv", stage, directory)
}

func extractZipEntry(file *zip.File, destination string) error {
	body, err := file.Open()
	if err != nil {
		return err
	}
	defer body.Close()
	return writeAtomic(destination, body, 0o600)
}

// Licensed plugin releases are Keygen artifacts <id>_<version>.zip, signed
// ed25519ph by Ludus; the license key authorizes the download. The values are
// those of the server's license flow (ludus-api/license.go). Plugins are
// versioned independently of Ludus, and their Keygen packages also hold the
// legacy Go plugin releases (<id>_<version>.so).
const (
	keygenAPI          = "https://license.ludus.cloud/v1/accounts/baaa4d02-5c5e-413d-8af1-f7846db1a838"
	keygenProductLudus = "5722ca04-715d-4969-9130-a051532b7579"
)

var keygenArtifactKey, _ = hex.DecodeString("7990d22676174928335ce3b5eb96dd294b970fdb1427f9e4c0b84e9f8f9a9c50")

type licensedPlugin struct{ id, packageID string }

func (p licensedPlugin) artifact(version string) string { return p.id + "_" + version + ".zip" }

var (
	enterprisePlugin  = licensedPlugin{enterprisePluginID, "a8ecdfa4-6cf7-4a7c-93cc-95fe44c94d14"}
	antisandboxPlugin = licensedPlugin{antisandboxPluginID, "a335f37d-e603-405c-8c99-0bb3185a87e8"}
)

// pluginReleases talks to Keygen as the license: it downloads the newest
// release of licensed plugins in channel and releases machine activations.
type pluginReleases struct {
	api, licenseKey, channel string
	publicKey                ed25519.PublicKey
}

// newPluginReleases also reads beta plugin releases for a beta Ludus version.
// Keygen channels are inclusive: beta lists rc and stable releases too.
func newPluginReleases(licenseKey, version string) pluginReleases {
	channel := "stable"
	if strings.Contains(version, "-beta") {
		channel = "beta"
	}
	return pluginReleases{api: keygenAPI, licenseKey: licenseKey, channel: channel, publicKey: keygenArtifactKey}
}

type keygenRelease struct {
	ID         string `json:"id"`
	Attributes struct {
		Version string `json:"version"`
	} `json:"attributes"`
}

type keygenArtifact struct {
	Attributes struct {
		Filename string `json:"filename"`
	} `json:"attributes"`
	Relationships struct {
		Release struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		} `json:"release"`
	} `json:"relationships"`
}

// request sends method to an API path as the license and decodes the JSON:API
// document of a 200 or 303 response; 204 and 404 decode nothing. client must
// not follow redirects: an artifact answers 303 with its storage location.
func (r pluginReleases) request(ctx context.Context, client *http.Client, method, path string, document any) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.api+"/"+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/vnd.api+json")
	req.Header.Set("Keygen-Version", "1.7")
	req.Header.Set("Authorization", "License "+r.licenseKey)
	req.Header.Set("User-Agent", "Ludus-Installer/"+Version)
	response, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("license server: %w", err)
	}
	defer response.Body.Close()
	body := io.LimitReader(response.Body, 1<<20)
	switch response.StatusCode {
	case http.StatusNoContent, http.StatusNotFound:
		return response.StatusCode, response.Header, nil
	case http.StatusOK, http.StatusSeeOther:
		if err := json.NewDecoder(body).Decode(document); err != nil {
			return 0, nil, fmt.Errorf("decode license server response: %w", err)
		}
		return response.StatusCode, response.Header, nil
	}
	var failure struct {
		Errors []struct{ Title, Detail string } `json:"errors"`
	}
	if json.NewDecoder(body).Decode(&failure) == nil && len(failure.Errors) > 0 {
		return 0, nil, fmt.Errorf("license server: %s: %s", failure.Errors[0].Title, failure.Errors[0].Detail)
	}
	return 0, nil, fmt.Errorf("license server returned HTTP %d", response.StatusCode)
}

// deactivateMachine releases the license's activation of the machine with
// fingerprint. It reports false when the license has no such machine.
func (r pluginReleases) deactivateMachine(ctx context.Context, client *http.Client, fingerprint string) (bool, error) {
	status, _, err := r.request(ctx, client, http.MethodDelete, "machines/"+url.PathEscape(fingerprint), nil)
	return status == http.StatusNoContent, err
}

// keygenList requests every page of a collection the license can access.
func keygenList[T any](ctx context.Context, r pluginReleases, client *http.Client, path string, query url.Values) ([]T, error) {
	var items []T
	query.Set("page[size]", "100")
	for number := 1; ; number++ {
		query.Set("page[number]", strconv.Itoa(number))
		var page struct {
			Data  []T `json:"data"`
			Links struct {
				Next *string `json:"next"`
			} `json:"links"`
		}
		if _, _, err := r.request(ctx, client, http.MethodGet, path+"?"+query.Encode(), &page); err != nil {
			return nil, err
		}
		items = append(items, page.Data...)
		if page.Links.Next == nil {
			return items, nil
		}
	}
}

// latest returns the semantically newest release of plugin in the channel that
// has its package ZIP. Legacy Go plugin releases share the Keygen package and
// can be newer, so neither the newest release nor its semantic upgrade will do.
func (r pluginReleases) latest(ctx context.Context, client *http.Client, plugin licensedPlugin) (keygenRelease, error) {
	releases, err := keygenList[keygenRelease](ctx, r, client, "releases", url.Values{"product": {keygenProductLudus}, "package": {plugin.packageID}, "channel": {r.channel}, "status": {"PUBLISHED"}})
	if err != nil {
		return keygenRelease{}, err
	}
	versions := make(map[string]string, len(releases))
	for _, release := range releases {
		versions[release.ID] = release.Attributes.Version
	}
	// Artifacts cannot be filtered by package; the release IDs select it.
	artifacts, err := keygenList[keygenArtifact](ctx, r, client, "artifacts", url.Values{"product": {keygenProductLudus}, "channel": {r.channel}, "filetype": {"zip"}})
	if err != nil {
		return keygenRelease{}, err
	}
	var newest keygenRelease
	for _, artifact := range artifacts {
		id := artifact.Relationships.Release.Data.ID
		version, ok := versions[id]
		if !ok || artifact.Attributes.Filename != plugin.artifact(version) {
			continue
		}
		if newest.ID == "" || semver.Compare("v"+version, "v"+newest.Attributes.Version) > 0 {
			newest.ID, newest.Attributes.Version = id, version
		}
	}
	if newest.ID == "" {
		return keygenRelease{}, fmt.Errorf("no %s plugin package release is available to this license", plugin.id)
	}
	return newest, nil
}

// download saves the latest release of plugin to destination, then verifies
// its signature and package layout. The license key is never sent to the
// artifact storage.
func (r pluginReleases) download(ctx context.Context, plugin licensedPlugin, destination string) error {
	api := artifactHTTPClient()
	api.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	defer api.CloseIdleConnections()
	release, err := r.latest(ctx, api, plugin)
	if err != nil {
		return err
	}
	name := plugin.artifact(release.Attributes.Version)
	var artifact struct {
		Data struct {
			Attributes struct {
				Signature string `json:"signature"`
			} `json:"attributes"`
		} `json:"data"`
	}
	status, header, err := r.request(ctx, api, http.MethodGet, "releases/"+url.PathEscape(release.ID)+"/artifacts/"+url.PathEscape(name), &artifact)
	if err != nil {
		return err
	}
	if status != http.StatusSeeOther || header.Get("Location") == "" {
		return fmt.Errorf("license server has no download for %s", name)
	}
	signature, err := base64.RawStdEncoding.DecodeString(artifact.Data.Attributes.Signature)
	if err != nil {
		return fmt.Errorf("%s has a malformed signature", name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, header.Get("Location"), nil)
	if err != nil {
		return err
	}
	storage := artifactHTTPClient()
	defer storage.CloseIdleConnections()
	response, err := storage.Do(req)
	if err != nil {
		return fmt.Errorf("download %s failed: %w", name, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s returned HTTP %d", name, response.StatusCode)
	}
	hash := sha512.New()
	if err := writeAtomic(destination, io.TeeReader(response.Body, hash), 0o600); err != nil {
		return err
	}
	digest := hash.Sum(nil)
	// Keygen signs with the package or the product UUID as the context.
	if !slices.ContainsFunc([]string{plugin.packageID, keygenProductLudus}, func(signingContext string) bool {
		return ed25519.VerifyWithOptions(r.publicKey, digest, signature, &ed25519.Options{Hash: crypto.SHA512, Context: signingContext}) == nil
	}) {
		return fmt.Errorf("%s failed signature verification", name)
	}
	return validatePluginPackage(destination, plugin.id)
}
