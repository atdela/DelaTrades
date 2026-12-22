//go:build ignore

// Command release automates DelaTrader's version bump, parallel cross-platform
// build, packaging, and concurrent GitHub Release upload.
//
// Install once for instant startup:
//
//	go run tools/release.go setup
//
// Common commands:
//
//	dela-ai-release changelog 0.12.14
//	dela-ai-release bump 0.12.14
//	dela-ai-release build -platform darwin/arm64,windows/amd64
//	dela-ai-release upload -publish
//	dela-ai-release cut 0.12.14 -mode local   # build & publish locally (~25-35s)
//	dela-ai-release cut 0.12.14 -mode tag     # push tag for GitHub Actions (~2s local)
package main

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	mygoCLIVersion   = "v0.11.1"
	winresVersion    = "v0.3.3"
	defaultKeyRel    = "Library/Application Support/mygo/update-keys/Candle/mygo-update.key"
	newKeyRel        = ".config/mygo/update-keys/mygo-update.key"
	defaultRepo      = "atdela/DelaTrades"
	defaultPlatforms = "darwin/universal,windows/amd64,windows/386"
)

type mygoConfig struct {
	Name       string `json:"name"`
	Identifier string `json:"identifier"`
	Version    string `json:"version"`
	Out        string `json:"out"`
	Updates    struct {
		GitHub    string `json:"github"`
		Changelog string `json:"changelog"`
	} `json:"updates"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	if _, err := os.Stat("work/mygo.json"); err != nil {
		fatalf("run from the repository root (work/mygo.json not found): %v", err)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "setup":
		err = cmdSetup(args)
	case "changelog":
		err = cmdChangelog(args)
	case "bump":
		err = cmdBump(args)
	case "build":
		err = cmdBuild(args)
	case "upload":
		err = cmdUpload(args)
	case "cut":
		err = cmdCut(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		usage()
		fatalf("unknown command %q", cmd)
	}
	if err != nil {
		fatalf("%s: %v", cmd, err)
	}
}

func usage() {
	fmt.Print(`DelaTrader fast release tool

Commands:
  setup       Pre-install mygo, go-winres, and dela-ai-release into GOBIN
  changelog   Draft a CHANGELOG.md section from commits since the last tag
  bump        Update version across mygo.json, docs, READMEs, and Windows .syso
  build       Build platforms in parallel and stage all release assets
  upload      Upload staged release assets concurrently to GitHub Releases
  cut         Run tests, bump, commit, tag, push, and optionally build+publish

Run "release <command> -h" for flags.
`)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "release: "+format+"\n", args...)
	os.Exit(1)
}

func loadMyGoConfig() (mygoConfig, error) {
	data, err := os.ReadFile("work/mygo.json")
	if err != nil {
		return mygoConfig{}, err
	}
	var cfg mygoConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return mygoConfig{}, err
	}
	if cfg.Updates.GitHub == "" {
		cfg.Updates.GitHub = defaultRepo
	}
	return cfg, nil
}

func goBinDir() string {
	if out, err := exec.Command("go", "env", "GOBIN").Output(); err == nil {
		if d := strings.TrimSpace(string(out)); d != "" {
			return d
		}
	}
	if out, err := exec.Command("go", "env", "GOPATH").Output(); err == nil {
		if d := strings.TrimSpace(string(out)); d != "" {
			return filepath.Join(d, "bin")
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "go", "bin")
}

func findTool(name string) string {
	bin := filepath.Join(goBinDir(), name)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// cmdSetup pre-installs pinned mygo, go-winres, and this release CLI into GOBIN
// so every release avoids repeated `go run` compilation overhead.
func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	t0 := time.Now()
	binDir := goBinDir()
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, 3)

	steps := []struct {
		idx  int
		name string
		fn   func() error
	}{
		{0, "mygo@" + mygoCLIVersion, func() error {
			return runCmd(".", nil, "go", "install", "github.com/egoist/mygo/cmd/mygo@"+mygoCLIVersion)
		}},
		{1, "go-winres@" + winresVersion, func() error {
			return runCmd(".", nil, "go", "install", "github.com/tc-hib/go-winres@"+winresVersion)
		}},
		{2, "dela-ai-release", func() error {
			out := filepath.Join(binDir, "dela-ai-release")
			if runtime.GOOS == "windows" {
				out += ".exe"
			}
			return runCmd(".", nil, "go", "build", "-o", out, "tools/release.go")
		}},
	}
	for _, s := range steps {
		wg.Add(1)
		go func(s struct {
			idx  int
			name string
			fn   func() error
		}) {
			defer wg.Done()
			fmt.Printf("  installing %s...\n", s.name)
			errs[s.idx] = s.fn()
		}(s)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			return fmt.Errorf("%s: %w", steps[i].name, e)
		}
	}
	fmt.Printf("setup done in %s (%s)\n", time.Since(t0).Round(time.Millisecond), binDir)
	return nil
}

// cmdChangelog drafts a new CHANGELOG.md section from git commits since the last tag.
func cmdChangelog(args []string) error {
	fs := flag.NewFlagSet("changelog", flag.ExitOnError)
	dry := fs.Bool("dry-run", false, "print draft without writing CHANGELOG.md")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: release changelog [-dry-run] <version>")
	}
	ver := strings.TrimPrefix(fs.Arg(0), "v")
	if !validSemver(ver) {
		return fmt.Errorf("invalid version %q (expected X.Y.Z)", ver)
	}
	existing, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		return err
	}
	if extractChangelogNotes(string(existing), ver) != "" {
		fmt.Printf("CHANGELOG.md already has section ## %s\n", ver)
		return nil
	}
	lastTagBytes, _ := exec.Command("git", "describe", "--tags", "--abbrev=0").Output()
	lastTag := strings.TrimSpace(string(lastTagBytes))
	revRange := "HEAD"
	if lastTag != "" {
		revRange = lastTag + "..HEAD"
	}
	out, err := exec.Command("git", "log", revRange, "--no-merges", "--pretty=format:%s").Output()
	if err != nil {
		return fmt.Errorf("git log %s: %w", revRange, err)
	}
	var bullets []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "gitignore:") {
			continue
		}
		bullets = append(bullets, "- "+line)
	}
	if len(bullets) == 0 {
		bullets = []string{"- 维护更新与修复"}
	}
	section := fmt.Sprintf("## %s\n\n%s\n", ver, strings.Join(bullets, "\n"))
	if *dry {
		fmt.Print(section)
		return nil
	}
	text := string(existing)
	idx := strings.Index(text, "\n## ")
	var updated string
	if idx >= 0 {
		updated = text[:idx+1] + section + "\n" + text[idx+1:]
	} else {
		updated = strings.TrimRight(text, "\n") + "\n\n" + section
	}
	if err := writeFileAtomic("CHANGELOG.md", []byte(updated), 0o644); err != nil {
		return err
	}
	fmt.Printf("drafted ## %s in CHANGELOG.md (%d items since %s)\n", ver, len(bullets), lastTag)
	return nil
}

// cmdBump updates version strings in mygo.json, docs, READMEs, and Windows .syso files.
func cmdBump(args []string) error {
	fs := flag.NewFlagSet("bump", flag.ExitOnError)
	skipSyso := fs.Bool("skip-syso", false, "do not regenerate Windows .syso resources")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: release bump [-skip-syso] <version>")
	}
	nextVer := strings.TrimPrefix(fs.Arg(0), "v")
	if !validSemver(nextVer) {
		return fmt.Errorf("invalid version %q (expected X.Y.Z)", nextVer)
	}
	t0 := time.Now()
	cfg, err := loadMyGoConfig()
	if err != nil {
		return err
	}
	oldVer := cfg.Version
	if oldVer == "" {
		return errors.New("work/mygo.json has empty version")
	}

	files := []string{
		"work/mygo.json",
		"README.md",
		"README.zh-CN.md",
		"docs/index.html",
		"docs/zh.html",
		"docs/llms.txt",
	}
	today := time.Now().Format("2006-01-02")
	dateRe := regexp.MustCompile(`Current Release: v` + regexp.QuoteMeta(nextVer) + ` \(\d{4}-\d{2}-\d{2}\)`)

	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		text := string(raw)
		if oldVer != nextVer {
			text = strings.ReplaceAll(text, oldVer, nextVer)
		}
		if f == "docs/llms.txt" {
			text = dateRe.ReplaceAllString(text, fmt.Sprintf("Current Release: v%s (%s)", nextVer, today))
		}
		if text != string(raw) {
			if err := writeFileAtomic(f, []byte(text), 0o644); err != nil {
				return err
			}
			fmt.Printf("  updated %s (%s -> %s)\n", f, oldVer, nextVer)
		}
	}

	if !*skipSyso {
		if err := regenWinRes(nextVer); err != nil {
			return err
		}
	}
	fmt.Printf("bump %s done in %s\n", nextVer, time.Since(t0).Round(time.Millisecond))
	return nil
}

func regenWinRes(ver string) error {
	winresBin := findTool("go-winres")
	runWinRes := func(dir string, args []string) error {
		if winresBin != "" {
			return runCmd(dir, nil, winresBin, args...)
		}
		full := append([]string{"run", "github.com/tc-hib/go-winres@" + winresVersion}, args...)
		return runCmd(dir, nil, "go", full...)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = runWinRes("work", []string{
			"simply", "--arch", "amd64", "--icon", "assets/icon.png", "--manifest", "gui",
			"--product-name", "DelaTrader", "--file-description", "DelaTrader K 线图",
			"--product-version", ver, "--file-version", ver, "--original-filename", "DelaTrader.exe",
		})
	}()
	go func() {
		defer wg.Done()
		errs[1] = runWinRes("work/cmd/candleshim", []string{
			"simply", "--arch", "amd64", "--icon", "../../assets/icon.png", "--manifest", "gui",
			"--product-name", "DelaTrader", "--file-description", "DelaTrader（原 OpenBar / Candle）",
			"--product-version", ver, "--file-version", ver, "--original-filename", "Candle.exe",
		})
	}()
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return fmt.Errorf("go-winres: %w", e)
		}
	}
	fmt.Printf("  regenerated Windows .syso resources (%s)\n", ver)
	return nil
}

// cmdBuild compiles requested platforms in parallel and packages all GitHub
// Release assets into <out>/release/.
func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	platformsFlag := fs.String("platform", defaultPlatforms, "comma-separated platforms (darwin/universal,windows/amd64,windows/386)")
	outFlag := fs.String("out", "outputs", "output base directory")
	keyFlag := fs.String("key", "", "path to mygo-update.key (falls back to MYGO_UPDATER_PRIVATE_KEY or default key paths)")
	allowUnsigned := fs.Bool("allow-unsigned", false, "allow building without updater signing key (for PR previews)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	t0 := time.Now()
	cfg, err := loadMyGoConfig()
	if err != nil {
		return err
	}
	ver := cfg.Version
	targets := splitNonEmpty(*platformsFlag)
	if len(targets) == 0 {
		return errors.New("no platforms specified")
	}

	outAbs, err := filepath.Abs(*outFlag)
	if err != nil {
		return err
	}
	stageDir := filepath.Join(outAbs, "release")
	if err := os.RemoveAll(stageDir); err != nil {
		return err
	}
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}

	var privKey string
	if !*allowUnsigned {
		privKey, err = resolveSigningKey(*keyFlag)
		if err != nil {
			return err
		}
		if privKey == "" {
			return errors.New("no signing key found: set MYGO_UPDATER_PRIVATE_KEY, pass -key, or use -allow-unsigned")
		}
	}

	// Ensure CHANGELOG has notes when signing (mygo build requires it).
	if privKey != "" {
		cl, err := os.ReadFile("CHANGELOG.md")
		if err != nil {
			return err
		}
		if extractChangelogNotes(string(cl), ver) == "" {
			return fmt.Errorf("CHANGELOG.md lacks a \"## %s\" section", ver)
		}
	}

	// Build candleshim if windows/amd64 is requested.
	if slices.Contains(targets, "windows/amd64") {
		ts := time.Now()
		if err := os.MkdirAll("work/resources/windows-amd64", 0o755); err != nil {
			return err
		}
		if err := runCmd("work", []string{"GOOS=windows", "GOARCH=amd64"},
			"go", "build", "-trimpath", "-ldflags", "-s -w -H=windowsgui",
			"-o", "resources/windows-amd64/Candle.exe", "./cmd/candleshim"); err != nil {
			return fmt.Errorf("build candleshim: %w", err)
		}
		fmt.Printf("  built candleshim in %s\n", time.Since(ts).Round(time.Millisecond))
	}

	mygoBin := findTool("mygo")
	if mygoBin == "" {
		fmt.Printf("  tip: run 'go run tools/release.go setup' once to pre-install mygo and save ~5s per build\n")
	}

	// Build each platform concurrently into its own isolated output dir so
	// SHA256SUMS and staging directories never collide.
	type buildRes struct {
		target string
		dir    string
		dur    time.Duration
		err    error
	}
	results := make([]buildRes, len(targets))
	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(i int, target string) {
			defer wg.Done()
			tp := time.Now()
			slug := strings.ReplaceAll(target, "/", "-")
			platOut := filepath.Join(outAbs, ".plat-"+slug)
			_ = os.RemoveAll(platOut)

			var extraEnv []string
			if privKey != "" {
				extraEnv = append(extraEnv, "MYGO_UPDATER_PRIVATE_KEY="+privKey)
			}
			mygoArgs := []string{"build", "-platform", target, "-skip-installer", "-o", platOut}
			var cmdErr error
			if mygoBin != "" {
				cmdErr = runCmd("work", extraEnv, mygoBin, mygoArgs...)
			} else {
				full := append([]string{"run", "github.com/egoist/mygo/cmd/mygo@" + mygoCLIVersion}, mygoArgs...)
				cmdErr = runCmd("work", extraEnv, "go", full...)
			}
			results[i] = buildRes{target: target, dir: filepath.Join(platOut, slug), dur: time.Since(tp), err: cmdErr}
		}(i, target)
	}
	wg.Wait()

	for _, r := range results {
		if r.err != nil {
			return fmt.Errorf("mygo build %s: %w", r.target, r.err)
		}
		fmt.Printf("  built %s in %s\n", r.target, r.dur.Round(time.Millisecond))
	}

	// Stage release assets concurrently (copy + rename DMG + build Windows ZIP).
	var stageWg sync.WaitGroup
	stageErrs := make([]error, len(results))
	for i, r := range results {
		stageWg.Add(1)
		go func(i int, r buildRes) {
			defer stageWg.Done()
			switch r.target {
			case "darwin/arm64":
				stageErrs[i] = stageDarwin(r.dir, stageDir, ver)
			case "darwin/universal":
				stageErrs[i] = stageDarwinUniversal(r.dir, stageDir, ver)
			case "windows/amd64":
				stageErrs[i] = stageWindows(r.dir, stageDir, ver)
			case "windows/386":
				stageErrs[i] = stageWindows386(r.dir, stageDir, ver)
			}
		}(i, r)
	}
	stageWg.Wait()
	for _, e := range stageErrs {
		if e != nil {
			return e
		}
	}

	// Also mirror built platform folders to <out>/<slug> for local inspection.
	for _, r := range results {
		slug := strings.ReplaceAll(r.target, "/", "-")
		dst := filepath.Join(outAbs, slug)
		_ = os.RemoveAll(dst)
		if err := os.Rename(r.dir, dst); err != nil {
			return err
		}
		_ = os.RemoveAll(filepath.Dir(r.dir))
	}

	entries, _ := os.ReadDir(stageDir)
	fmt.Printf("\nstaged %d release assets in %s (total %s):\n", len(entries), stageDir, time.Since(t0).Round(time.Millisecond))
	for _, e := range entries {
		info, _ := e.Info()
		if info != nil {
			fmt.Printf("  %-48s %8.2f MB\n", e.Name(), float64(info.Size())/(1024*1024))
		}
	}
	return nil
}

func stageDarwin(srcDir, stageDir, ver string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		src := filepath.Join(srcDir, name)
		switch {
		case strings.HasSuffix(name, ".dmg"):
			dst := filepath.Join(stageDir, fmt.Sprintf("DelaTrader-v%s-macos-arm64.dmg", ver))
			if err := copyFile(src, dst); err != nil {
				return err
			}
		case strings.HasSuffix(name, ".tar.gz"),
			strings.HasSuffix(name, ".delta"),
			strings.HasPrefix(name, "update-") && strings.HasSuffix(name, ".json"):
			if err := copyFile(src, filepath.Join(stageDir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func stageWindows(srcDir, stageDir, ver string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		src := filepath.Join(srcDir, name)
		switch {
		case name == "DelaTrader.exe",
			strings.HasSuffix(name, ".tar.gz"),
			strings.HasSuffix(name, ".delta"),
			strings.HasPrefix(name, "update-") && strings.HasSuffix(name, ".json"):
			if err := copyFile(src, filepath.Join(stageDir, name)); err != nil {
				return err
			}
		}
	}
	zipPath := filepath.Join(stageDir, fmt.Sprintf("DelaTrader-v%s-windows-x64.zip", ver))
	return buildWindowsZip(srcDir, zipPath)
}

// stageDarwinUniversal packages the universal DMG plus the updater archive,
// manifest, and install.sh under the DelaTrader-v<ver>-macos-universal name.
func stageDarwinUniversal(srcDir, stageDir, ver string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		src := filepath.Join(srcDir, name)
		switch {
		case strings.HasSuffix(name, ".dmg"):
			dst := filepath.Join(stageDir, fmt.Sprintf("DelaTrader-v%s-macos-universal.dmg", ver))
			if err := copyFile(src, dst); err != nil {
				return err
			}
		case strings.HasSuffix(name, ".tar.gz"),
			strings.HasSuffix(name, ".delta"),
			strings.HasPrefix(name, "update-") && strings.HasSuffix(name, ".json"),
			name == "install.sh":
			if err := copyFile(src, filepath.Join(stageDir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// stageWindows386 packages the 32-bit Windows exe, update archive, manifest,
// and a windows-x86 ZIP built by the same helper as the amd64 asset.
func stageWindows386(srcDir, stageDir, ver string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		src := filepath.Join(srcDir, name)
		switch {
		case name == "DelaTrader.exe",
			strings.HasSuffix(name, ".tar.gz"),
			strings.HasSuffix(name, ".delta"),
			strings.HasPrefix(name, "update-") && strings.HasSuffix(name, ".json"):
			if err := copyFile(src, filepath.Join(stageDir, name)); err != nil {
				return err
			}
		}
	}
	zipPath := filepath.Join(stageDir, fmt.Sprintf("DelaTrader-v%s-windows-x86.zip", ver))
	return buildWindowsZip(srcDir, zipPath)
}

// buildWindowsZip puts DelaTrader.exe, LICENSE, and licenses/ under DelaTrader/
// without Candle.exe or .mygo-files.
func buildWindowsZip(srcDir, zipPath string) error {
	f, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.DefaultCompression)
	})

	addFile := func(diskPath, zipName string) error {
		info, err := os.Stat(diskPath)
		if err != nil {
			return err
		}
		hdr, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(zipName)
		hdr.Method = zip.Deflate
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		in, err := os.Open(diskPath)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(w, in)
		return err
	}

	for _, top := range []string{"DelaTrader.exe", "LICENSE"} {
		if err := addFile(filepath.Join(srcDir, top), filepath.Join("DelaTrader", top)); err != nil {
			zw.Close()
			f.Close()
			return err
		}
	}
	licDir := filepath.Join(srcDir, "licenses")
	if err := filepath.WalkDir(licDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		return addFile(p, filepath.Join("DelaTrader", rel))
	}); err != nil {
		zw.Close()
		f.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// cmdUpload uploads all files in <out>/release/ concurrently to GitHub Releases
// (binary/archive assets first, update-*.json manifests last) and optionally publishes.
func cmdUpload(args []string) error {
	fs := flag.NewFlagSet("upload", flag.ExitOnError)
	outFlag := fs.String("out", "outputs", "output base directory containing release/")
	publish := fs.Bool("publish", false, "publish release (set draft=false and make_latest=true) after all assets upload")
	concurrency := fs.Int("concurrency", 8, "number of concurrent asset uploads")
	if err := fs.Parse(args); err != nil {
		return err
	}

	t0 := time.Now()
	cfg, err := loadMyGoConfig()
	if err != nil {
		return err
	}
	ver := cfg.Version
	tag := "v" + ver
	repo := cfg.Updates.GitHub

	token, err := githubToken()
	if err != nil {
		return err
	}
	cl, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		return err
	}
	notes := extractChangelogNotes(string(cl), ver)
	if notes == "" {
		return fmt.Errorf("CHANGELOG.md has no ## %s section", ver)
	}

	stageDir := filepath.Join(*outFlag, "release")
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return fmt.Errorf("reading %s: %w", stageDir, err)
	}
	var primary, manifests []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(stageDir, e.Name())
		if strings.HasPrefix(e.Name(), "update-") && strings.HasSuffix(e.Name(), ".json") {
			manifests = append(manifests, p)
		} else {
			primary = append(primary, p)
		}
	}
	if len(primary)+len(manifests) == 0 {
		return fmt.Errorf("no assets found in %s", stageDir)
	}

	client := &ghClient{repo: repo, token: token, http: &http.Client{Timeout: 10 * time.Minute}}
	rel, err := client.ensureDraftRelease(tag, notes)
	if err != nil {
		return err
	}
	fmt.Printf("  release %s ready (id=%d draft=%v, existing assets=%d)\n", tag, rel.ID, rel.Draft, len(rel.Assets))

	uploadBatch := func(paths []string) error {
		if len(paths) == 0 {
			return nil
		}
		sem := make(chan struct{}, max(1, *concurrency))
		var wg sync.WaitGroup
		errs := make([]error, len(paths))
		for i, p := range paths {
			wg.Add(1)
			go func(i int, p string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				tu := time.Now()
				name := filepath.Base(p)
				if existingID, ok := rel.assetByName(name); ok {
					if err := client.deleteAsset(existingID); err != nil {
						errs[i] = fmt.Errorf("delete old %s: %w", name, err)
						return
					}
				}
				if err := client.uploadAsset(rel.UploadURL, p); err != nil {
					errs[i] = fmt.Errorf("upload %s: %w", name, err)
					return
				}
				fmt.Printf("  uploaded %-48s (%s)\n", name, time.Since(tu).Round(time.Millisecond))
			}(i, p)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				return e
			}
		}
		return nil
	}

	if err := uploadBatch(primary); err != nil {
		return err
	}
	if err := uploadBatch(manifests); err != nil {
		return err
	}

	if *publish {
		if err := client.publishRelease(rel.ID); err != nil {
			return err
		}
		fmt.Printf("published %s in %s: https://github.com/%s/releases/tag/%s\n",
			tag, time.Since(t0).Round(time.Millisecond), repo, tag)
		return nil
	}
	fmt.Printf("uploaded %d assets to draft %s in %s\n", len(primary)+len(manifests), tag, time.Since(t0).Round(time.Millisecond))
	return nil
}

// cmdCut orchestrates test -> bump -> commit -> tag -> push -> (local build+publish | tag-only CI).
func cmdCut(args []string) error {
	fs := flag.NewFlagSet("cut", flag.ExitOnError)
	mode := fs.String("mode", "local", "release mode: local (build & upload here) or tag (push tag for GitHub Actions)")
	skipTests := fs.Bool("skip-tests", false, "skip running go test ./... before releasing")
	dryRun := fs.Bool("dry-run", false, "validate and print steps without committing, pushing, or uploading")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: release cut [-mode local|tag] [-skip-tests] [-dry-run] <version>")
	}
	ver := strings.TrimPrefix(fs.Arg(0), "v")
	if !validSemver(ver) {
		return fmt.Errorf("invalid version %q (expected X.Y.Z)", ver)
	}
	if *mode != "local" && *mode != "tag" {
		return fmt.Errorf("invalid -mode %q (want local or tag)", *mode)
	}

	t0 := time.Now()
	cl, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		return err
	}
	if extractChangelogNotes(string(cl), ver) == "" {
		return fmt.Errorf("CHANGELOG.md lacks \"## %s\" (run 'release changelog %s' first)", ver, ver)
	}

	if !*skipTests {
		tt := time.Now()
		fmt.Println("==> running offline tests...")
		if err := runCmd("work", nil, "go", "test", "./..."); err != nil {
			return fmt.Errorf("tests failed: %w", err)
		}
		fmt.Printf("  tests passed in %s\n", time.Since(tt).Round(time.Millisecond))
	}

	if *dryRun {
		fmt.Printf("dry-run OK for v%s (mode=%s)\n", ver, *mode)
		return nil
	}

	if err := cmdBump([]string{ver}); err != nil {
		return err
	}

	commitFiles := []string{
		"CHANGELOG.md",
		"work/mygo.json",
		"README.md",
		"README.zh-CN.md",
		"docs/index.html",
		"docs/zh.html",
		"docs/llms.txt",
		"work/rsrc_windows_amd64.syso",
		"work/cmd/candleshim/rsrc_windows_amd64.syso",
	}
	if err := runCmd(".", nil, "git", append([]string{"add"}, commitFiles...)...); err != nil {
		return err
	}
	// Commit only if staged changes exist (idempotent on retries).
	if exec.Command("git", "diff", "--cached", "--quiet").Run() != nil {
		msg := fmt.Sprintf("release: v%s", ver)
		if err := runCmd(".", nil, "git", "commit", "-m", msg); err != nil {
			return err
		}
	}
	tag := "v" + ver
	if exec.Command("git", "rev-parse", "-q", "--verify", "refs/tags/"+tag).Run() != nil {
		if err := runCmd(".", nil, "git", "tag", tag); err != nil {
			return err
		}
	}
	if err := runCmd(".", nil, "git", "push", "origin", "main", tag); err != nil {
		return err
	}

	if *mode == "tag" {
		cfg, _ := loadMyGoConfig()
		fmt.Printf("pushed %s in %s; track GitHub Actions at https://github.com/%s/actions\n",
			tag, time.Since(t0).Round(time.Millisecond), cfg.Updates.GitHub)
		return nil
	}

	if err := cmdBuild(nil); err != nil {
		return err
	}
	if err := cmdUpload([]string{"-publish"}); err != nil {
		return err
	}
	fmt.Printf("release %s complete in %s\n", tag, time.Since(t0).Round(time.Millisecond))
	return nil
}

// --- GitHub Releases REST API client ---

type ghClient struct {
	repo  string
	token string
	http  *http.Client
}

type ghRelease struct {
	ID        int64     `json:"id"`
	TagName   string    `json:"tag_name"`
	Draft     bool      `json:"draft"`
	UploadURL string    `json:"upload_url"`
	Assets    []ghAsset `json:"assets"`
}

type ghAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (r *ghRelease) assetByName(name string) (int64, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a.ID, true
		}
	}
	return 0, false
}

func (c *ghClient) doJSON(method, endpoint string, body any, out any) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, endpoint, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s -> %s: %s", method, endpoint, resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (c *ghClient) ensureDraftRelease(tag, notes string) (*ghRelease, error) {
	// List recent releases to find drafts too (GET /releases/tags/<tag> ignores drafts).
	var rels []ghRelease
	if _, err := c.doJSON(http.MethodGet, fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=20", c.repo), nil, &rels); err != nil {
		return nil, err
	}
	for i := range rels {
		if rels[i].TagName == tag {
			return &rels[i], nil
		}
	}
	payload := map[string]any{
		"tag_name": tag,
		"name":     tag,
		"body":     notes,
		"draft":    true,
	}
	var created ghRelease
	if _, err := c.doJSON(http.MethodPost, fmt.Sprintf("https://api.github.com/repos/%s/releases", c.repo), payload, &created); err != nil {
		return nil, err
	}
	return &created, nil
}

func (c *ghClient) deleteAsset(id int64) error {
	_, err := c.doJSON(http.MethodDelete, fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", c.repo, id), nil, nil)
	return err
}

func (c *ghClient) uploadAsset(uploadTemplate, filePath string) error {
	base, _, _ := strings.Cut(uploadTemplate, "{")
	endpoint := base + "?name=" + url.QueryEscape(filepath.Base(filePath))
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, f)
	if err != nil {
		return err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", contentTypeFor(filePath))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func (c *ghClient) publishRelease(id int64) error {
	payload := map[string]any{
		"draft":       false,
		"make_latest": "true",
	}
	_, err := c.doJSON(http.MethodPatch, fmt.Sprintf("https://api.github.com/repos/%s/releases/%d", c.repo, id), payload, nil)
	return err
}

func contentTypeFor(p string) string {
	switch filepath.Ext(p) {
	case ".dmg":
		return "application/x-apple-diskimage"
	case ".zip":
		return "application/zip"
	case ".exe":
		return "application/vnd.microsoft.portable-executable"
	case ".gz":
		return "application/gzip"
	case ".json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}

// --- Helpers ---

func resolveSigningKey(flagPath string) (string, error) {
	if flagPath != "" {
		b, err := os.ReadFile(flagPath)
		return strings.TrimSpace(string(b)), err
	}
	if v := strings.TrimSpace(os.Getenv("MYGO_UPDATER_PRIVATE_KEY")); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil
	}
	p := filepath.Join(home, defaultKeyRel)
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	p = filepath.Join(home, newKeyRel)
	if b, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

func githubToken() (string, error) {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, nil
		}
	}
	out, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return "", errors.New("GitHub auth missing: run 'gh auth login' or set GH_TOKEN")
	}
	return strings.TrimSpace(string(out)), nil
}

func extractChangelogNotes(md, ver string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	want := "## " + ver
	var out []string
	in := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			if in {
				break
			}
			if trimmed == want || strings.HasPrefix(trimmed, want+" ") || strings.HasPrefix(trimmed, want+"（") {
				in = true
				continue
			}
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func validSemver(v string) bool {
	return regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`).MatchString(v)
}

func splitNonEmpty(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func runCmd(dir string, extraEnv []string, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	return cmd.Run()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// reorderFlags moves flags before positional arguments so callers can write
// either "release cut 0.12.14 -mode tag" or "release cut -mode tag 0.12.14".
func reorderFlags(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && flagTakesValue(a) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func flagTakesValue(f string) bool {
	name := strings.TrimLeft(f, "-")
	switch name {
	case "mode", "platform", "out", "key", "concurrency":
		return true
	}
	return false
}
