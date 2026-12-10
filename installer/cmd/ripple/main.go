package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/8h9x/FortniteCNManifestArchive/installer/internal/downloader"
	"github.com/8h9x/FortniteCNManifestArchive/installer/internal/extractor"
	"github.com/8h9x/FortniteCNManifestArchive/installer/internal/manifest"
)

type config struct {
	outputDir         string
	mirrorHost        string
	remoteManifestURL string
	buildQuery        string
	localManifestPath string
	noWrap            bool
	concurrency       int
	keepArchives      bool
	skipVerify        bool
}

func main() {
	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := run(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "\nError: %v\n", err)
		os.Exit(1)
	}
}

// parseArgs accepts flags before or after the optional manifest path.
func parseArgs(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("ripple", flag.ContinueOnError)
	fs.StringVar(&cfg.outputDir, "out", ".", "Output parent directory")
	fs.StringVar(&cfg.mirrorHost, "host", "", "QQ CDN mirror host (e.g. wgdl.qq.com, dlied1.qq.com, down.qq.com)")
	fs.StringVar(&cfg.remoteManifestURL, "remote-manifest", "", "Remote manifest URL")
	fs.StringVar(&cfg.buildQuery, "build", "", "Build CL or Wegame version from the archive dictionary")
	fs.BoolVar(&cfg.noWrap, "no-wrap", false, "Extract directly into output directory without creating a wrapper folder")
	fs.IntVar(&cfg.concurrency, "concurrency", 4, "Number of concurrent chunk downloads")
	fs.BoolVar(&cfg.keepArchives, "keep-archives", false, "Keep downloaded .7z archive parts after extraction")
	fs.BoolVar(&cfg.skipVerify, "skip-verify", false, "Skip MD5 verification of downloaded chunks")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: ripple [manifest-filepath] [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return cfg, err
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}

	switch len(positional) {
	case 0:
	case 1:
		cfg.localManifestPath = positional[0]
	default:
		return cfg, fmt.Errorf("unexpected extra arguments: %v", positional[1:])
	}
	return cfg, nil
}

func run(ctx context.Context, cfg config) error {
	start := time.Now()

	m, name, err := resolveManifest(ctx, cfg)
	if err != nil {
		return err
	}

	installDir := cfg.outputDir
	if !cfg.noWrap {
		installDir = filepath.Join(installDir, name)
	}
	installDir, err = filepath.Abs(installDir)
	if err != nil {
		return err
	}

	groups := m.ArchiveGroups()
	if len(groups) == 0 {
		return errors.New("no .7z archive packages found in manifest")
	}

	var parts []manifest.Package
	var totalBytes int64
	for _, g := range groups {
		parts = append(parts, g.Parts...)
		for _, p := range g.Parts {
			totalBytes += p.SizeBytes
		}
	}

	fmt.Printf("Target directory : %s\n", installDir)
	fmt.Printf("Archive groups   : %d (%d chunks, %s)\n", len(groups), len(parts), formatBytes(totalBytes))
	if cfg.mirrorHost != "" {
		fmt.Printf("Mirror host      : %s\n", cfg.mirrorHost)
	}
	fmt.Println()

	cacheDir := filepath.Join(installDir, ".ripple-cache")

	fmt.Println("Downloading chunks...")
	dlStart := time.Now()
	err = downloader.DownloadPackages(ctx, parts, downloader.Options{
		CacheDir:    cacheDir,
		MirrorHost:  cfg.mirrorHost,
		Concurrency: cfg.concurrency,
		SkipVerify:  cfg.skipVerify,
		OnProgress:  func(p downloader.Progress) { printDownloadProgress(p, dlStart) },
	})
	fmt.Println()
	if err != nil {
		return err
	}

	fmt.Println("Extracting archives...")
	for i, g := range groups {
		paths := make([]string, len(g.Parts))
		for j, p := range g.Parts {
			paths[j] = filepath.Join(cacheDir, p.Filename)
		}

		label := fmt.Sprintf("[%d/%d] %s", i+1, len(groups), g.Name)
		err := extractor.ExtractArchive(ctx, label, paths, installDir, printExtractProgress)
		fmt.Println()
		if err != nil {
			return err
		}
	}

	if !cfg.keepArchives {
		if err := os.RemoveAll(cacheDir); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to remove cache directory %s: %v\n", cacheDir, err)
		}
	}

	fmt.Printf("\nDone! Installed to %s in %s.\n", installDir, time.Since(start).Round(time.Second))
	return nil
}

// resolveManifest loads the manifest the requested and returns it along with
// the name to use for the install folder.
func resolveManifest(ctx context.Context, cfg config) (manifest.Manifest, string, error) {
	switch {
	case cfg.localManifestPath != "":
		m, err := loadLocalManifest(cfg.localManifestPath)
		return m, m.DepotName(), err
	case cfg.remoteManifestURL != "":
		m, err := loadRemoteManifest(ctx, cfg.remoteManifestURL, cfg.mirrorHost)
		return m, m.DepotName(), err
	}

	entry, err := pickBuild(ctx, cfg.buildQuery)
	if err != nil {
		return manifest.Manifest{}, "", err
	}
	fmt.Printf("Selected build: %s (Wegame Ver %s)\n", entry.CL, entry.WegameVer)

	m, err := loadRemoteManifest(ctx, entry.ManifestURL, cfg.mirrorHost)
	return m, entry.CL, err
}

// pickBuild finds a build in the archive dictionary, prompting if no query was given.
func pickBuild(ctx context.Context, query string) (manifest.DictionaryEntry, error) {
	fmt.Println("Fetching build dictionary...")
	dict, err := manifest.FetchDictionary(ctx)
	if err != nil {
		return manifest.DictionaryEntry{}, err
	}
	if query == "" {
		return promptBuildSelection(dict)
	}
	entry, ok := dict.Find(query)
	if !ok {
		return manifest.DictionaryEntry{}, fmt.Errorf("build %q not found in dictionary", query)
	}
	return entry, nil
}

func loadLocalManifest(path string) (manifest.Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return manifest.Manifest{}, err
	}
	m, err := decodeManifest(data, func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join(filepath.Dir(path), name))
	})
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("load %s: %w", path, err)
	}
	return m, nil
}

func loadRemoteManifest(ctx context.Context, rawURL, mirrorHost string) (manifest.Manifest, error) {
	if mirrorHost != "" && isQQHost(rawURL) {
		var err error
		if rawURL, err = manifest.RewriteHost(rawURL, mirrorHost); err != nil {
			return manifest.Manifest{}, err
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return manifest.Manifest{}, err
	}

	data, err := httpGet(ctx, rawURL)
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("fetch manifest: %w", err)
	}
	m, err := decodeManifest(data, func(name string) ([]byte, error) {
		return httpGet(ctx, u.JoinPath("..", name).String())
	})
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("load %s: %w", rawURL, err)
	}
	return m, nil
}

// decodeManifest parses a *_version.list. If data is a *_verify.json instead, it
// loads the version list that file points to via readSibling.
func decodeManifest(data []byte, readSibling func(name string) ([]byte, error)) (manifest.Manifest, error) {
	if trimmed := bytes.TrimSpace(data); bytes.HasPrefix(trimmed, []byte("{")) {
		name, err := manifest.VersionListName(trimmed)
		if err != nil {
			return manifest.Manifest{}, fmt.Errorf("verify JSON: %w", err)
		}
		if data, err = readSibling(name); err != nil {
			return manifest.Manifest{}, fmt.Errorf("read %s referenced by verify JSON: %w", name, err)
		}
	}
	return manifest.Decode(bytes.NewReader(data))
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

func httpGet(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %s from %s", resp.Status, rawURL)
	}
	return io.ReadAll(resp.Body)
}

func isQQHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Host), "qq.com")
}

// promptBuildSelection lets the user pick a build by list number, narrowing the list with search text.
func promptBuildSelection(dict manifest.Dictionary) (manifest.DictionaryEntry, error) {
	scanner := bufio.NewScanner(os.Stdin)
	shown := dict

	for {
		fmt.Printf("\nAvailable Builds (%d):\n", len(shown))
		for i, e := range shown {
			fmt.Printf("  [%3d] %-24s (Ver %s)\n", i+1, e.CL, e.WegameVer)
		}
		fmt.Print("\nEnter number to install, search text to filter, 'all' to reset, or 'q' to quit: ")

		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return manifest.DictionaryEntry{}, err
			}
			return manifest.DictionaryEntry{}, errors.New("selection cancelled")
		}
		input := strings.TrimSpace(scanner.Text())

		switch {
		case input == "":
			continue
		case strings.EqualFold(input, "q"), strings.EqualFold(input, "quit"):
			return manifest.DictionaryEntry{}, errors.New("cancelled by user")
		case strings.EqualFold(input, "all"):
			shown = dict
			continue
		}

		if n, err := strconv.Atoi(input); err == nil {
			if n >= 1 && n <= len(shown) {
				return shown[n-1], nil
			}
			// fallback to numeric wegame version match
			if e, ok := dict.Find(input); ok {
				return e, nil
			}
			fmt.Printf("Invalid selection %d (choose 1-%d).\n", n, len(shown))
			continue
		}

		var matches manifest.Dictionary
		query := strings.ToLower(input)
		for _, e := range dict {
			if strings.Contains(strings.ToLower(e.CL), query) || e.WegameVer == input {
				matches = append(matches, e)
			}
		}
		switch len(matches) {
		case 0:
			fmt.Printf("No builds matching %q.\n", input)
		case 1:
			return matches[0], nil
		default:
			shown = matches
		}
	}
}

func printDownloadProgress(p downloader.Progress, start time.Time) {
	var pct, speed float64
	if p.TotalBytes > 0 {
		pct = float64(p.DownloadedBytes) / float64(p.TotalBytes) * 100
	}
	if elapsed := time.Since(start).Seconds(); elapsed > 0 {
		speed = float64(p.DownloadedBytes) / elapsed
	}

	fmt.Printf("\r  %s %5.1f%%  %s / %s  (%s/s)  [%d/%d files]   ",
		renderBar(pct, 25), pct, formatBytes(p.DownloadedBytes), formatBytes(p.TotalBytes),
		formatBytes(int64(speed)), p.CompletedFiles, p.TotalFiles)
}

func printExtractProgress(p extractor.Progress) {
	var pct float64
	if p.TotalBytes > 0 {
		pct = float64(p.ExtractedBytes) / float64(p.TotalBytes) * 100
	}

	name := p.CurrentFile
	if len(name) > 36 {
		name = "..." + name[len(name)-33:]
	}
	fmt.Printf("\r  %s %s %5.1f%%  [%d/%d] %s   ",
		p.ArchiveName, renderBar(pct, 25), pct, p.ExtractedFiles, p.TotalFiles, name)
}

func renderBar(pct float64, width int) string {
	filled := int(min(max(pct, 0), 100) / 100 * float64(width))
	return "[" + strings.Repeat("=", filled) + strings.Repeat(" ", width-filled) + "]"
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
