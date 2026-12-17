package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wublabdubdub/cndbgo"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(req *http.Request, code int, headers http.Header, body io.Reader) *http.Response {
	return &http.Response{Request: req, StatusCode: code, Header: headers, Body: io.NopCloser(body), ContentLength: -1}
}

func TestBundledCatalogAndSelection(t *testing.T) {
	m, err := BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		db, os, release, arch, glibc, mode, edition, format, tier string
	}{
		{tuner.DM8, "kylin", "V10", "aarch64", "2.28", "", "", "iso", MatchExact},
		{tuner.DM8, "openeuler", "24.03.2", "aarch64", "2.38", "", "", "iso", MatchExact},
		{tuner.Kingbase, "debian", "12", "aarch64", "2.36", "", "", "deb", MatchFamily},
		{tuner.HighGo, "centos", "7.9", "x86_64", "2.17", "", "", "bin", MatchGeneric},
		{tuner.HighGo, "rocky", "9", "amd64", "2.34", "", "see", "rpm", MatchGeneric},
	} {
		t.Run(tc.db+"/"+tc.os+"/"+tc.edition, func(t *testing.T) {
			h := Host{System: "linux", OS: tc.os, Version: tc.release, Family: FamilyFor(tc.os, tc.release, ""), Arch: tc.arch,
				Glibc: tc.glibc, SSLAbis: []string{"1.1", "3"}}
			p, tier, err := SelectPackage(m, tc.db, h, SelectionOptions{Mode: tc.mode, Edition: tc.edition})
			if err != nil || p.Format != tc.format || tier != tc.tier {
				t.Fatalf("selection %#v %q %v", p, tier, err)
			}
		})
	}
	if NormalizeMajor(tuner.Kingbase, "V8") != "v8" || NormalizeMajor(tuner.HighGo, "9.0.10") != "v9.0" ||
		NormalizeMajor(tuner.Vastbase, "3") != "v3.0" || NormalizeMajor(tuner.DM8, "DM8") != "dm8" {
		t.Fatal("major aliases")
	}
	if _, err := RequestedMajor(tuner.HighGo, "v9.0", "see"); err == nil {
		t.Fatal("accepted incompatible edition")
	}
	h := Host{System: "linux", OS: "rocky", Version: "9.5", Family: "rhel9", Arch: "amd64", Glibc: "2.16"}
	if _, _, err := SelectPackage(m, tuner.DM8, h, SelectionOptions{}); err == nil {
		t.Fatal("accepted lower glibc")
	} else {
		var noMatch *NoMatchingPackage
		if !errors.As(err, &noMatch) {
			t.Fatalf("unexpected error %v", err)
		}
	}
}

func pkgFromBytes(path string, data []byte) Package {
	n := int64(len(data))
	sum, err := sha256Reader(bytes.NewReader(data))
	if err != nil {
		panic(err)
	}
	return Package{Path: path, Size: &n, SHA256: &sum}
}

func TestAvailabilitySpecificityPriorityAndABI(t *testing.T) {
	generic := pkgFromBytes("pkgs/generic.iso", []byte("available"))
	generic.Engine, generic.Arch, generic.Format, generic.Match.Generic = tuner.DM8, "amd64", "iso", true
	exact := Package{Engine: tuner.DM8, Arch: "amd64", Format: "iso", Path: "pkgs/exact.iso",
		Match: MatchRules{Exact: []string{"rocky:9"}}, Priority: 100}
	specific := exact
	specific.Path, specific.Priority, specific.MinGlibc, specific.SSLABI = "pkgs/specific.iso", -1, "2.34", "3"
	specific.Match.Exact = []string{"rocky:9.5"}
	family := exact
	family.Path, family.Match = "pkgs/family.iso", MatchRules{Family: []string{"rhel9"}}
	m := &Manifest{Packages: []Package{generic, exact, specific, family}}
	h := Host{OS: "rocky", Version: "9.5.1", Family: "rhel9", Arch: "x86_64", Glibc: "2.34", SSLAbis: []string{"3"}}
	selectPath := func(options SelectionOptions, want, tier string) {
		t.Helper()
		p, got, err := SelectPackage(m, tuner.DM8, h, options)
		if err != nil || p.Path != want || got != tier {
			t.Fatalf("picked %q/%s, wanted %q/%s: %v", p.Path, got, want, tier, err)
		}
	}
	selectPath(SelectionOptions{}, specific.Path, MatchExact)
	selectPath(SelectionOptions{PreferPublished: true}, generic.Path, MatchGeneric)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pkgs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, family.Path), []byte("offline"), 0o600); err != nil {
		t.Fatal(err)
	}
	selectPath(SelectionOptions{PreferPublished: true, LocalDir: dir}, family.Path, MatchFamily)
	h.SSLAbis = nil
	selectPath(SelectionOptions{}, exact.Path, MatchExact)
	h.ABIUnknown = true
	selectPath(SelectionOptions{}, specific.Path, MatchExact)
	m.Packages = append(m.Packages, specific)
	if _, _, err := SelectPackage(m, tuner.DM8, h, SelectionOptions{}); err == nil {
		t.Fatal("accepted ambiguous media")
	}
	outside := filepath.Join(t.TempDir(), "media")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, specific.Path)); err != nil {
		t.Fatal(err)
	}
	if LocalArtifact(dir, specific) != "" {
		t.Fatal("selected external artifact")
	}
}

func TestManifestValidationAndCacheSource(t *testing.T) {
	for _, replacement := range []struct{ old, new string }{
		{`"schema": 1`, `"schema": true`},
		{`"pkgs/dm8/dm8-linux-amd64.iso"`, `"pkgs/../escape"`},
		{`"size": null`, `"size": true`},
		{`"sha256": null`, `"sha256": "INVALID"`},
		{`"priority": 0`, `"priority": false`},
		{`"generic": true`, `"other": true`},
		{`"format": "iso"`, `"format": null`},
		{`"license_required": true`, `"license_required": null`},
	} {
		data := strings.Replace(cndbgo.ManifestJSON, replacement.old, replacement.new, 1)
		if data == cndbgo.ManifestJSON {
			t.Fatalf("fixture missing %s", replacement.old)
		}
		if _, err := DecodeManifest([]byte(data)); err == nil {
			t.Errorf("accepted %s", replacement.new)
		}
	}
	m, err := BundledManifest()
	if err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(t.TempDir(), ".state", "manifest.json")
	if err := SaveManifestCache(cache, "https://mirror.example/root/", m); err != nil {
		t.Fatal(err)
	}
	loaded, mirror, err := LoadManifestCache(cache, "https://mirror.example/root")
	if err != nil || mirror != "https://mirror.example/root" || len(loaded.Packages) != len(m.Packages) {
		t.Fatalf("cache %q %v", mirror, err)
	}
	if _, _, err := LoadManifestCache(cache, DefaultMirror); err == nil {
		t.Fatal("accepted cache from wrong source")
	}
	data, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["extra"] = []byte(`true`)
	data, _ = json.Marshal(fields)
	if err := os.WriteFile(cache, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadManifestCache(cache, ""); err == nil {
		t.Fatal("accepted invalid cache wrapper")
	}
	alias := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(filepath.Dir(cache), alias); err != nil {
		t.Fatal(err)
	}
	if err := SaveManifestCache(filepath.Join(alias, "manifest.json"), DefaultMirror, m); err == nil {
		t.Fatal("wrote through symlinked cache directory")
	}
}

func TestManifestFetchAndHostRelease(t *testing.T) {
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.UserAgent() != UserAgent || r.URL.Path != "/release/manifest.json" {
			t.Errorf("request %s %q", r.URL, r.UserAgent())
		}
		requests.Add(1)
		return response(r, http.StatusOK, nil, strings.NewReader(cndbgo.ManifestJSON)), nil
	})}
	m, err := ManifestFrom(context.Background(), ManifestOptions{Mirror: "https://fixture.example/release/", Client: client})
	if err != nil || m.Schema != 1 || requests.Load() != 1 {
		t.Fatalf("manifest %v %v requests %d", m, err, requests.Load())
	}
	if _, err := ManifestFrom(context.Background(), ManifestOptions{DryRun: true, Client: client}); err != nil || requests.Load() != 1 {
		t.Fatalf("embedded manifest %v", err)
	}
	release := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(release, []byte("ID=example\nID_LIKE=\"other rhel\"\nVERSION_ID='9.5'\nPRETTY_NAME=\"An OS\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := OSRelease(release)
	if err != nil || info["PRETTY_NAME"] != "An OS" || FamilyFor(info["ID"], info["VERSION_ID"], info["ID_LIKE"]) != "rhel9" ||
		FamilyFor("centos", "7.9", "") != "rhel7" || FamilyFor("sles", "15", "") != "suse" ||
		!AtLeast("2.17", "2.17.0") || AtLeast("2.9", "2.17") || AtLeast("", "2.17") {
		t.Fatalf("host parsing %#v %v", info, err)
	}
	host := Probe(t.TempDir())
	if host.CPU < 1 || host.PageSize < 512 || host.System == "" || host.Arch == "" ||
		(host.Disk != "ssd" && host.Disk != "hdd") {
		t.Fatalf("probe %#v", host)
	}
}

func TestLoadBootstrapManifestBoundToSavedMirror(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	source := filepath.Join(dir, "mirror")
	if err := os.WriteFile(path, []byte(cndbgo.ManifestJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadManifestCache(path, "https://requested.example"); err == nil {
		t.Fatal("accepted a bare manifest without a recorded source")
	}
	if err := os.WriteFile(source, []byte("https://mirror.example/release/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, mirror, err := LoadManifestCache(path, "https://mirror.example/release")
	if err != nil || mirror != "https://mirror.example/release" || len(m.Packages) == 0 {
		t.Fatalf("bootstrap cache from %q: %v", mirror, err)
	}
	if _, _, err := LoadManifestCache(path, "https://different.example"); err == nil {
		t.Fatal("accepted a different source")
	}
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, source); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadManifestCache(path, ""); err == nil {
		t.Fatal("accepted a linked source record")
	}
	if err := SaveManifestCache(path, "https://structured.example", m); err != nil {
		t.Fatal(err)
	}
	if _, mirror, err := LoadManifestCache(path, ""); err != nil || mirror != "https://structured.example" {
		t.Fatalf("metadata cache from %q: %v", mirror, err)
	}
}
