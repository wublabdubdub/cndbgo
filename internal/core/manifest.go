package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/wublabdubdub/cndbgo"
	"github.com/wublabdubdub/cndbgo/internal/tuner"
)

const (
	ManifestLimit      = 2 * MiB
	ManifestCacheLimit = 4 * MiB
)

var Majors = map[string][]string{
	tuner.DM8: {"dm8"}, tuner.Kingbase: {"v9", "v8"}, tuner.Vastbase: {"v3.0", "v2.2"}, tuner.HighGo: {"v9.0", "v4.5"},
}

var majorAliases = map[string]map[string]string{
	tuner.DM8:      {"8": "dm8", "dm8": "dm8"},
	tuner.Kingbase: {"9": "v9", "8": "v8"},
	tuner.Vastbase: {"3": "v3.0", "3.0": "v3.0", "2.2": "v2.2"},
	tuner.HighGo:   {"9": "v9.0", "9.0": "v9.0", "9.0.10": "v9.0", "4.5": "v4.5"},
}

var (
	HighGoEditions = map[string]string{"v9.0": "enterprise", "v4.5": "see"}
	pathPattern    = regexp.MustCompile("^" + PathPattern + "$")
	digestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	abiPattern     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
)

type Manifest struct {
	Schema      int               `json:"schema"`
	Description string            `json:"description,omitempty"`
	Licenses    map[string]string `json:"licenses"`
	Packages    []Package         `json:"packages"`
}

type MatchRules struct {
	Exact   []string `json:"exact,omitempty"`
	Family  []string `json:"family,omitempty"`
	Generic bool     `json:"generic,omitempty"`
}

type Package struct {
	Engine          string     `json:"engine"`
	Arch            string     `json:"arch"`
	OS              string     `json:"os,omitempty"`
	Version         string     `json:"version,omitempty"`
	Major           string     `json:"major,omitempty"`
	Format          string     `json:"format"`
	Kind            string     `json:"kind,omitempty"`
	Path            string     `json:"path"`
	Match           MatchRules `json:"match"`
	Priority        int        `json:"priority"`
	MinGlibc        string     `json:"min_glibc,omitempty"`
	SSLABI          string     `json:"ssl_abi,omitempty"`
	Size            *int64     `json:"size"`
	SHA256          *string    `json:"sha256"`
	Edition         string     `json:"edition,omitempty"`
	LicenseRequired bool       `json:"license_required,omitempty"`
	Modes           []string   `json:"modes,omitempty"`
}

func (p Package) Published() bool { return p.Size != nil && p.SHA256 != nil }

func (p *Package) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return Error("清单介质记录无效")
	}
	for _, key := range []string{"size", "sha256", "match"} {
		if _, found := fields[key]; !found {
			return fmt.Errorf("清单介质缺少 %s 字段", key)
		}
	}
	for _, key := range []string{"engine", "arch", "os", "version", "major", "format", "kind", "path", "match", "priority", "edition", "license_required", "modes"} {
		if bytes.Equal(fields[key], []byte("null")) {
			return fmt.Errorf("清单介质字段无效 %s", key)
		}
	}
	for _, key := range []string{"os", "major", "edition", "format", "kind", "min_glibc", "ssl_abi"} {
		if bytes.Equal(fields[key], []byte(`""`)) {
			return fmt.Errorf("清单介质字段无效 %s", key)
		}
	}
	var rules map[string]json.RawMessage
	if err := json.Unmarshal(fields["match"], &rules); err != nil || rules == nil {
		return Error("清单匹配规则无效")
	}
	for key, value := range rules {
		if (key != "exact" && key != "family" && key != "generic") || bytes.Equal(value, []byte("null")) {
			return Error("清单匹配规则无效")
		}
	}
	for _, values := range []json.RawMessage{rules["exact"], rules["family"], fields["modes"]} {
		if len(values) == 0 {
			continue
		}
		var items []*string
		if err := json.Unmarshal(values, &items); err != nil || slices.Contains(items, nil) {
			return Error("清单兼容模式或匹配规则无效")
		}
	}
	type plainPackage Package
	if err := json.Unmarshal(data, (*plainPackage)(p)); err != nil {
		return err
	}
	if p.Format == "" {
		p.Format = p.Kind
	}
	return nil
}

func RelativePath(value string) (string, error) {
	if !pathPattern.MatchString(value) {
		return "", Error("清单中的介质路径无效")
	}
	if path.IsAbs(value) || value == "." || path.Clean(value) != value || slices.Contains(strings.Split(value, "/"), "..") {
		return "", Error("清单中的介质路径必须是规范的相对路径")
	}
	return value, nil
}

func NormalizeMajor(db, version string) string {
	return majorAliases[db][strings.TrimPrefix(strings.ToLower(version), "v")]
}

func RequestedMajor(db, version, edition string) (string, error) {
	majors := Majors[db]
	if len(majors) == 0 {
		return "", fmt.Errorf("未知数据库 %s", db)
	}
	if version == "" {
		if db == tuner.HighGo && edition == "see" {
			return "v4.5", nil
		}
		return majors[0], nil
	}
	major := NormalizeMajor(db, version)
	if major == "" {
		return "", fmt.Errorf("%s 不支持大版本 %s，支持 %s", db, version, strings.ToUpper(strings.Join(majors, " / ")))
	}
	if db == tuner.HighGo && edition != "" && HighGoEditions[major] != edition {
		return "", fmt.Errorf("highgo -v %s 与 --edition %s 冲突，%s 对应 %s", version, edition, strings.ToUpper(major), HighGoEditions[major])
	}
	return major, nil
}

func PackageMajor(p Package) string {
	if p.Major != "" {
		return p.Major
	}
	if p.Engine == tuner.HighGo && p.Edition != "" {
		major, _ := RequestedMajor(p.Engine, "", p.Edition)
		return major
	}
	version := strings.TrimLeft(strings.ToLower(p.Version), "v")
	for _, major := range Majors[p.Engine] {
		prefix := strings.TrimLeft(major, "v")
		if rest, found := strings.CutPrefix(version, prefix); found && (rest == "" || rest[0] < '0' || rest[0] > '9') {
			return major
		}
	}
	major, _ := RequestedMajor(p.Engine, "", "")
	return major
}

// PublishedDefaults recovers the selection used by a repository that ships
// a single published medium for this engine and architecture.
func PublishedDefaults(m *Manifest, db, arch string) (major, mode string) {
	var only *Package
	for i := range m.Packages {
		pkg := &m.Packages[i]
		if pkg.Engine != db || pkg.Arch != arch || !pkg.Published() {
			continue
		}
		if only != nil {
			return "", ""
		}
		only = pkg
	}
	if only == nil {
		return "", ""
	}
	mode, _ = tuner.CompatibilityMode(db, "")
	if len(only.Modes) != 0 && !slices.Contains(only.Modes, mode) {
		mode = only.Modes[0]
	}
	return PackageMajor(*only), mode
}

func ValidateManifest(m *Manifest) error {
	if m == nil || m.Schema != 1 {
		return Error("不支持的清单版本")
	}
	if m.Packages == nil || m.Licenses == nil {
		return Error("清单缺少 packages 或 licenses")
	}
	for _, db := range tuner.Engines {
		u, err := url.Parse(m.Licenses[db])
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s 缺少 HTTPS 授权入口", db)
		}
	}
	seen := make(map[string]bool, len(m.Packages))
	for i := range m.Packages {
		p := &m.Packages[i]
		locator, err := RelativePath(p.Path)
		if err != nil {
			return err
		}
		if !slices.Contains(tuner.Engines[:], p.Engine) ||
			!slices.Contains([]string{"amd64", "arm64", "loongarch64", "sw64"}, p.Arch) ||
			(locator != "pkgs" && !strings.HasPrefix(locator, "pkgs/")) {
			return fmt.Errorf("清单介质记录无效 %s", locator)
		}
		if seen[locator] || locator == "pkgs" {
			return fmt.Errorf("清单介质路径重复或不完整 %s", locator)
		}
		seen[locator] = true
		format := p.Format
		if format == "" {
			format = p.Kind
		}
		if !slices.Contains([]string{"iso", "tar.gz", "tar.bz2", "rpm", "deb", "bin"}, format) ||
			(p.Kind != "" && p.Kind != format) {
			return fmt.Errorf("清单介质格式无效 %s", locator)
		}
		if format == "bin" && (p.Engine != tuner.HighGo || p.Edition != "enterprise") {
			return fmt.Errorf("BIN 介质仅用于瀚高企业版 %s", locator)
		}
		if p.OS != "" && p.OS != "linux" {
			return fmt.Errorf("清单介质系统无效 %s", locator)
		}
		if (p.SHA256 == nil) != (p.Size == nil) || (p.Published() && (!digestPattern.MatchString(*p.SHA256) || *p.Size < 1)) {
			return fmt.Errorf("清单大小或 SHA256 无效 %s", locator)
		}
		if p.Edition != "" && p.Edition != "enterprise" && p.Edition != "see" {
			return fmt.Errorf("清单版本类型无效 %s", locator)
		}
		for _, r := range p.Version {
			if r != ' ' && (!unicode.IsPrint(r) || unicode.IsSpace(r)) {
				return fmt.Errorf("清单版本无效 %s", locator)
			}
		}
		if p.Major != "" && (!slices.Contains(Majors[p.Engine], p.Major) ||
			(p.Engine == tuner.HighGo && p.Edition != "" && HighGoEditions[p.Major] != p.Edition)) {
			return fmt.Errorf("清单大版本无效 %s", locator)
		}
		for _, mode := range p.Modes {
			if _, ok := tuner.DMCompatModes[mode]; !ok {
				return fmt.Errorf("清单兼容模式无效 %s", locator)
			}
		}
		for _, abi := range []string{p.MinGlibc, p.SSLABI} {
			if abi != "" && !abiPattern.MatchString(abi) {
				return fmt.Errorf("清单 ABI 字段无效 %s", locator)
			}
		}
	}
	return nil
}

func DecodeManifest(data []byte) (*Manifest, error) {
	if len(data) > ManifestLimit {
		return nil, Error("介质清单超过 2 MiB")
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if err := ValidateManifest(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func BundledManifest() (*Manifest, error) { return DecodeManifest([]byte(cndbgo.ManifestJSON)) }

type SelectionOptions struct {
	Edition         string
	Major           string
	Mode            string
	PreferPublished bool
	LocalDir        string
}

const (
	MatchExact   = "发行版版本"
	MatchFamily  = "发行版族"
	MatchGeneric = "通用"
)

func SelectPackage(m *Manifest, db string, host Host, options SelectionOptions) (Package, string, error) {
	major, err := RequestedMajor(db, options.Major, options.Edition)
	if err != nil {
		return Package{}, "", err
	}
	mode, err := tuner.CompatibilityMode(db, options.Mode)
	if err != nil {
		return Package{}, "", err
	}
	release := host.Version
	if len(release) > 1 && (release[0] == 'v' || release[0] == 'V') && release[1] >= '0' && release[1] <= '9' {
		release = release[1:]
	}
	exact, arch := host.OS+":"+release, NormalizeArch(host.Arch)
	type rank struct{ availability, tier, specificity, priority int }
	compare := func(a, b rank) int {
		for _, pair := range [][2]int{{a.availability, b.availability}, {a.tier, b.tier}, {a.specificity, b.specificity}, {a.priority, b.priority}} {
			if pair[0] != pair[1] {
				if pair[0] < pair[1] {
					return -1
				}
				return 1
			}
		}
		return 0
	}
	var best *Package
	var top rank
	tied := false
	for i := range m.Packages {
		p := &m.Packages[i]
		if p.Engine != db || p.Arch != arch || PackageMajor(*p) != major ||
			(len(p.Modes) != 0 && !slices.Contains(p.Modes, mode)) {
			continue
		}
		if db == tuner.HighGo && options.Edition != "" {
			edition := p.Edition
			if edition == "" {
				edition = HighGoEditions[major]
			}
			if edition != options.Edition {
				continue
			}
		}
		if !host.ABIUnknown && ((p.MinGlibc != "" && !AtLeast(host.Glibc, p.MinGlibc)) ||
			(p.SSLABI != "" && !slices.Contains(host.SSLAbis, p.SSLABI))) {
			continue
		}
		r := rank{priority: p.Priority}
		for _, rule := range p.Match.Exact {
			if exact == rule || strings.HasPrefix(exact, rule+".") {
				r.tier, r.specificity = 3, max(r.specificity, len(rule))
			}
		}
		if r.tier == 0 && host.Family != "" && slices.Contains(p.Match.Family, host.Family) {
			r.tier = 2
		}
		if r.tier == 0 && p.Match.Generic && (host.System == "" || host.System == "linux" || host.Fixture) {
			r.tier = 1
		}
		if r.tier == 0 {
			continue
		}
		if options.PreferPublished {
			if LocalArtifact(options.LocalDir, *p) != "" {
				r.availability = 2
			} else if p.Published() {
				r.availability = 1
			}
		}
		if best == nil || compare(r, top) > 0 {
			best, top, tied = p, r, false
		} else if r == top {
			tied = true
		}
	}
	if best == nil {
		return Package{}, "", &NoMatchingPackage{fmt.Sprintf("%s 无匹配介质（%s · %s · %s / %s），请查看支持矩阵",
			db, strings.ToUpper(major), mode, exact, arch)}
	}
	if tied {
		return Package{}, "", fmt.Errorf("%s 清单存在同级介质，请调整 priority", db)
	}
	return *best, [...]string{"", MatchGeneric, MatchFamily, MatchExact}[top.tier], nil
}

func LocalArtifact(local string, p Package) string {
	if local == "" {
		return ""
	}
	locator, err := RelativePath(p.Path)
	if err != nil {
		return ""
	}
	root, err := filepath.Abs(local)
	if err != nil {
		return ""
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	filename, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(locator)))
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, filename)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	if info, err := os.Stat(filename); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		return filename
	}
	return ""
}

func MirrorURL(base, locator string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || !httpScheme(u.Scheme) || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", Error("分发源必须为 HTTP 或 HTTPS 基础地址")
	}
	part := (&url.URL{Path: locator}).EscapedPath()
	return strings.TrimRight(base, "/") + "/" + part, nil
}

type manifestCache struct {
	Mirror   string    `json:"mirror"`
	Manifest *Manifest `json:"manifest"`
}

func LoadManifestCache(filename, mirror string) (*Manifest, string, error) {
	if filename == "" {
		filename = DefaultManifestCache
	}
	sourceFile := filepath.Join(filepath.Dir(filename), "mirror")
	// The bootstrap publishes a bare manifest after updating its source file.
	// Read that source on both sides of the manifest read to detect a change.
	savedSource, sourceErr := readLimited(sourceFile, 8*1024)
	data, err := readLimited(filename, ManifestCacheLimit)
	if err != nil {
		return nil, "", err
	}
	var cached manifestCache
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, "", Error("清单缓存格式无效")
	}
	if fields["mirror"] != nil || fields["manifest"] != nil {
		if len(fields) != 2 || fields["mirror"] == nil || fields["manifest"] == nil {
			return nil, "", Error("清单缓存格式无效")
		}
		if err := json.Unmarshal(data, &cached); err != nil {
			return nil, "", err
		}
		if err := ValidateManifest(cached.Manifest); err != nil {
			return nil, "", err
		}
	} else {
		currentSource, err := readLimited(sourceFile, 8*1024)
		if sourceErr != nil || err != nil || !bytes.Equal(savedSource, currentSource) {
			return nil, "", Error("清单缓存缺少可信来源")
		}
		cached.Mirror = strings.TrimRight(strings.TrimSpace(string(savedSource)), "/")
		cached.Manifest, err = DecodeManifest(data)
		if err != nil {
			return nil, "", err
		}
	}
	if !validManifestCacheSource(cached.Mirror) ||
		(mirror != "" && strings.TrimRight(mirror, "/") != cached.Mirror) {
		return nil, "", Error("清单缓存来源不匹配")
	}
	return cached.Manifest, cached.Mirror, nil
}

func SaveManifestCache(filename, mirror string, m *Manifest) error {
	if _, err := MirrorURL(mirror, "manifest.json"); err != nil {
		return err
	}
	return saveManifestCache(filename, mirror, m)
}

func SaveLocalManifestCache(filename, local string, m *Manifest) error {
	absolute, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	source := (&url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(absolute, "manifest.json"))}).String()
	return saveManifestCache(filename, source, m)
}

func validManifestCacheSource(source string) bool {
	if IsLocalManifestSource(source) {
		return true
	}
	_, err := MirrorURL(source, "manifest.json")
	return err == nil
}

func IsLocalManifestSource(source string) bool {
	u, err := url.Parse(source)
	return err == nil && u.Scheme == "file" && u.Host == "" && u.User == nil && path.IsAbs(u.Path) &&
		path.Base(u.Path) == "manifest.json" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func saveManifestCache(filename, mirror string, m *Manifest) error {
	if filename == "" {
		filename = DefaultManifestCache
	}
	if err := validateCacheParent(filename); err != nil {
		return err
	}
	if err := ValidateManifest(m); err != nil {
		return err
	}
	data, err := json.Marshal(manifestCache{strings.TrimRight(mirror, "/"), m})
	if err != nil {
		return err
	}
	if len(data) >= ManifestCacheLimit {
		return Error("介质清单缓存超过 4 MiB")
	}
	return AtomicWrite(filename, append(data, '\n'), 0o644)
}

func validateCacheParent(filename string) error {
	// Cache writes require a path with real directory components.
	dir, err := filepath.Abs(filepath.Dir(filename))
	if err != nil {
		return err
	}
	for current := dir; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil && !info.IsDir() {
			return fmt.Errorf("清单缓存目录无效 %s", current)
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

type ManifestOptions struct {
	Mirror   string
	LocalDir string
	DryRun   bool
	Client   *http.Client
	Timeout  time.Duration
	// Nil uses the default number of retries. Zero disables retries.
	Retries *int
}

func ManifestFrom(ctx context.Context, options ManifestOptions) (*Manifest, error) {
	if options.LocalDir != "" {
		data, err := readLimited(filepath.Join(options.LocalDir, "manifest.json"), ManifestLimit)
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("离线目录缺少 manifest.json %s", options.LocalDir)
		}
		if err != nil {
			return nil, err
		}
		return DecodeManifest(data)
	}
	mirror := options.Mirror
	if mirror == "" {
		mirror = DefaultMirror
	}
	if options.DryRun && mirror == DefaultMirror {
		return BundledManifest()
	}
	locator, err := MirrorURL(mirror, "manifest.json")
	if err != nil {
		return nil, err
	}
	timeout, retries := options.Timeout, HTTPRetries
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	if options.Retries != nil {
		retries = max(0, *options.Retries)
	}
	client := newHTTPClient(options.Client)
	for attempt := 0; ; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		response, err := request(reqCtx, client, http.MethodGet, locator, "", false)
		var data []byte
		if err == nil {
			if response.StatusCode != http.StatusOK {
				err = responseError(response)
			} else {
				data, err = readBounded(response.Body, ManifestLimit)
				response.Body.Close()
				if err == nil && response.ContentLength > int64(len(data)) {
					err = io.ErrUnexpectedEOF
				}
			}
		}
		cancel()
		if err == nil {
			return DecodeManifest(data)
		}
		if attempt >= retries || !retryable(err) || ctx.Err() != nil {
			return nil, err
		}
		if err := waitRetry(ctx, retryDelay(err, attempt)); err != nil {
			return nil, err
		}
	}
}
