package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tabuhana/bombers-server/internal/activities"
	"github.com/tabuhana/bombers-server/internal/apps"
	"github.com/tabuhana/bombers-server/internal/engines"
	"github.com/tabuhana/bombers-server/internal/readycopy"
	"github.com/tabuhana/bombers-server/internal/users"
)

// engineTypes answers the type of an engine this server holds, over the console's
// own pool: what a game's ready copy is built against.
func (c *Console) engineTypes(ctx context.Context, id string) (string, bool, error) {
	return engines.TypeOf(ctx, c.pool, id)
}

// runRebuild rebuilds every app, engine and game ready copy from its kept source.
// Builds can take a while, so it runs under its own generous deadline rather
// than the console's short per-command one.
func runRebuild(_ context.Context, c *Console, _ []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	wirings, err := users.SupportedWirings(ctx, c.pool)
	if err != nil {
		return fmt.Errorf("which wirings are in use: %w", err)
	}
	built, failed, err := apps.RebuildStale(ctx, c.pool, true, wirings)
	if err != nil {
		return fmt.Errorf("apps: %w", err)
	}
	fmt.Fprintf(c.out, "  apps: built %d, failed %d\n", built, failed)

	built, failed, err = engines.RebuildStale(ctx, c.pool, true, wirings)
	if err != nil {
		return fmt.Errorf("engines: %w", err)
	}
	fmt.Fprintf(c.out, "  engines: built %d, failed %d\n", built, failed)

	built, failed, err = activities.RebuildStale(ctx, c.pool, true, wirings, c.engineTypes)
	if err != nil {
		return fmt.Errorf("games: %w", err)
	}
	fmt.Fprintf(c.out, "  games: built %d, failed %d\n", built, failed)
	return nil
}

// Publishing games from the console — the same operator-curated model as the
// node store, extended for the one thing games have that nodes don't: assets.
//
// A game is a FOLDER:
//
//     word-sprint/
//       manifest.json      id, name, version, description, category, players
//       index.tsx          source — any text file outside assets/
//       assets/
//         sprites/ball.png
//         sfx/pop.wav
//
// Source files become the opaque {manifest, files} bundle the client compiles.
// Everything under assets/ is uploaded byte-for-byte to object storage and
// recorded, so a client can install the game and its art in one pass.

// maxAssetBytes bounds a single asset file. Generous for sprites and sound;
// small enough that a mistake (publishing a video) is caught here.
const maxAssetBytes = 16 << 20 // 16 MiB

// textExtensions are treated as source. Anything else outside assets/ is
// skipped with a warning rather than silently swept into the bundle.
var textExtensions = map[string]bool{
	".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".json": true, ".css": true, ".md": true, ".txt": true,
}

func runGames(ctx context.Context, c *Console, _ []string) error {
	records, err := activities.List(ctx, c.pool)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintln(c.out, "  no games published")
		return nil
	}
	for _, r := range records {
		assets, _ := activities.ListAssets(ctx, c.pool, r.ID)
		var bytes int64
		for _, a := range assets {
			bytes += a.Size
		}
		line := fmt.Sprintf("  %-24s %-28s %s", r.ID, r.Name, r.Version)
		if len(assets) > 0 {
			line += fmt.Sprintf("   %d asset(s), %s", len(assets), humanBytes(bytes))
		}
		fmt.Fprintln(c.out, line)
	}
	fmt.Fprintf(c.out, "%d game(s)\n", len(records))
	return nil
}

func runUnpublishGame(ctx context.Context, c *Console, args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(c.out, "  usage: unpublish-game <id>")
		return nil
	}
	id := args[0]
	// Unpublish announces `removed` itself, from inside its own transaction: this
	// console has no notify hub, so the HTTP server's announce listener is what
	// tells connected clients, and only a commit that really removed a row sends it.
	removed, stageID, err := activities.Unpublish(ctx, c.pool, id)
	if err != nil {
		return err
	}
	if !removed && stageID == "" {
		return fmt.Errorf("no game %q is published", id)
	}
	// The rows are gone; the bytes (the flat folder and every set, a pending
	// stage's included) are ours to clean up. Best effort and logged by the store.
	activities.RemoveItemFiles(ctx, c.media, id)
	if removed {
		fmt.Fprintf(c.out, "  unpublished %s\n", id)
	} else {
		fmt.Fprintf(c.out, "  %s was not live; removed its unfinished publish\n", id)
	}
	return nil
}

func runPublishGame(ctx context.Context, c *Console, args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(c.out, "  usage: publish-game <folder> [--contract N]")
		fmt.Fprintln(c.out, "  the folder holds manifest.json, source files, and an optional assets/ folder")
		fmt.Fprintln(c.out, "  --contract is the publishing client's number (1 to 1000000), default 1; the game is built first and nothing is stored if it won't build")
		return nil
	}
	// ONLY `--contract N` is the contract: a folder whose name ends in a number
	// stays a folder.
	contract := 1
	if len(args) >= 2 && args[len(args)-2] == "--contract" {
		n, cerr := strconv.Atoi(args[len(args)-1])
		if cerr != nil || n < 1 || n > 1_000_000 {
			return fmt.Errorf("--contract needs an integer from 1 to 1000000")
		}
		contract = n
		args = args[:len(args)-2]
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: publish-game <folder> [--contract N]")
	}
	dir := strings.Trim(strings.Join(args, " "), `"`)
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("read %q: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is a file — publish-game takes the game's FOLDER", dir)
	}

	manifestRaw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return fmt.Errorf("read manifest.json: %w", err)
	}
	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return fmt.Errorf("manifest.json is not valid JSON: %w", err)
	}
	if manifest.ID == "" || manifest.Name == "" {
		return fmt.Errorf("manifest.json needs at least an id and a name")
	}

	files, assets, err := readGameFolder(dir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no source files found in %q", dir)
	}

	var manifestAny any
	_ = json.Unmarshal(manifestRaw, &manifestAny)
	bundle, err := json.Marshal(map[string]any{"manifest": manifestAny, "files": files})
	if err != nil {
		return fmt.Errorf("build bundle: %w", err)
	}

	// BUILD BEFORE STORING, as the HTTP publish does: a game that won't build is
	// refused and nothing is stored.
	// One copy per wiring a client in use speaks, by the HTTP publish's rule: the
	// newest failing refuses, an older one failing is skipped with a warning.
	wirings, werr := users.SupportedWirings(ctx, c.pool)
	if werr != nil {
		fmt.Fprintf(c.out, "  (warning: could not read which wirings are in use, building the newest only: %v)\n", werr)
		wirings = nil
	}
	copies, err := readycopy.BuildAll(wirings, readycopy.Game, bundle, contract, func(id string) (string, bool, error) {
		return c.engineTypes(ctx, id)
	}, func(w int, e error) {
		fmt.Fprintf(c.out, "  (warning: no copy for wiring %d: %v)\n", w, e)
	})
	if err != nil {
		var be *readycopy.BuildError
		if errors.As(err, &be) {
			fmt.Fprintln(c.out, "  the game won't build — nothing was stored:")
			for _, m := range be.Messages {
				fmt.Fprintf(c.out, "    %s\n", m)
			}
			return nil
		}
		return fmt.Errorf("build %s: %w", manifest.ID, err)
	}

	// The staged publish, in this one process: the files are declared, put into a
	// set of their own and received, and the last one commits the version and
	// announces it (through the commit's own transaction, so the HTTP server's
	// listener pushes it though this console has no hub). A stop part-way leaves a
	// pending stage nothing serves, which a later sweep removes; the live version
	// is never half replaced. The console's own per-file cap is passed through, so
	// it is not lowered to the HTTP path's.
	staged := make([]activities.StagedFile, 0, len(assets))
	var total int64
	for _, a := range assets {
		staged = append(staged, activities.StagedFile{Path: a.path, ContentType: a.contentType, Data: a.data})
		total += int64(len(a.data))
	}
	store := c.media
	if len(staged) > 0 && store == nil {
		return fmt.Errorf("this game ships assets but no media store is configured")
	}
	if err := activities.PublishStaged(ctx, c.pool, store, activities.BundleInfo{
		ID: manifest.ID, Name: manifest.Name, Version: manifest.Version,
	}, bundle, contract, copies, staged, maxAssetBytes); err != nil {
		return err
	}

	// PublishStaged returns nil only once the version is live (the last file's
	// receive commits it, or there were no files and it committed at once).
	fmt.Fprintf(c.out, "  published %s (%s) %s — live\n", manifest.Name, manifest.ID, manifest.Version)
	fmt.Fprintf(c.out, "  %d source file(s)", len(files))
	if len(staged) > 0 {
		fmt.Fprintf(c.out, ", %d asset(s) — %s", len(staged), humanBytes(total))
	}
	fmt.Fprintln(c.out)
	return nil
}

type pendingAsset struct {
	path        string
	contentType string
	data        []byte
}

// readGameFolder splits a game folder into source text and asset bytes.
func readGameFolder(dir string) (map[string]string, []pendingAsset, error) {
	files := map[string]string{}
	var assets []pendingAsset

	root := filepath.Clean(dir)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if rel == "manifest.json" {
			return nil // carried separately, as the bundle's manifest
		}

		if strings.HasPrefix(rel, "assets/") {
			assetPath := strings.TrimPrefix(rel, "assets/")
			if !activities.ValidAssetPath(assetPath) {
				return fmt.Errorf("asset path %q is not allowed", assetPath)
			}
			if info.Size() > maxAssetBytes {
				return fmt.Errorf("asset %s is %s; the limit is %s",
					assetPath, humanBytes(info.Size()), humanBytes(maxAssetBytes))
			}
			data, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			assets = append(assets, pendingAsset{
				path:        assetPath,
				contentType: sniffContentType(assetPath, data),
				data:        data,
			})
			return nil
		}

		if !textExtensions[strings.ToLower(filepath.Ext(rel))] {
			return nil // not source, not an asset — leave it out of the bundle
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return files, assets, nil
}

// sniffContentType picks a type from the bytes, falling back to the extension
// for the formats http.DetectContentType is vague about (audio, fonts).
func sniffContentType(path string, data []byte) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".mp3":
		return "audio/mpeg"
	case ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".woff2":
		return "font/woff2"
	case ".json":
		return "application/json"
	}
	if ct := http.DetectContentType(data); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
