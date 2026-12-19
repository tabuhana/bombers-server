package console

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tabuhana/bombers-server/internal/packs"
)

// Publishing look-and-feel PACKS from the console. A pack is ONE kind — a THEME
// (colours, pure values) or a set of SOUNDS (clips) — never both, and never a
// wallpaper: a background belongs to the person using the client and nothing
// downloaded reaches it. Same operator-curated model as games.
//
// A pack is a FOLDER:
//
//     midnight/
//       pack.json          id, name, author, description, and a theme's vars
//       sounds/
//         ff14-chirp.mp3   a sound pack's clips, named whatever suits them
//         soft-tick.ogg
//
// pack.json is the bundle the client reads (theme variables live inside it);
// sounds/ is uploaded byte-for-byte to object storage. A clip's NAME means
// nothing to either side — the client assigns clips to sounds by its own wiring.
//
// This is one of TWO ways into the same operation — the other is the admin-
// gated POST /packs + PUT /packs/{id}/assets/*, for publishing from the client.
// The size caps live in the packs package so the two can't disagree about what
// fits.

func runPacks(ctx context.Context, c *Console, _ []string) error {
	records, err := packs.List(ctx, c.pool)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintln(c.out, "  no packs published")
		return nil
	}
	for _, r := range records {
		assets, _ := packs.ListAssets(ctx, c.pool, r.ID)
		var bytes int64
		for _, a := range assets {
			bytes += a.Size
		}
		line := fmt.Sprintf("  %-24s %-28s %s", r.ID, r.Name, r.Version)
		if len(assets) > 0 {
			line += fmt.Sprintf("   %d file(s), %s", len(assets), humanBytes(bytes))
		}
		fmt.Fprintln(c.out, line)
	}
	fmt.Fprintf(c.out, "%d pack(s)\n", len(records))
	return nil
}

func runUnpublishPack(ctx context.Context, c *Console, args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(c.out, "  usage: unpublish-pack <id>")
		return nil
	}
	id := args[0]
	// Unpublish announces `removed` itself, inside its own transaction: this
	// console has no notify hub, so the HTTP server's announce listener tells
	// connected clients, and only a commit that really removed a row sends it.
	removed, stageID, err := packs.Unpublish(ctx, c.pool, id)
	if err != nil {
		return err
	}
	if !removed && stageID == "" {
		return fmt.Errorf("no pack %q is published", id)
	}
	// The rows are gone; the bytes (every set, a pending stage's included) are
	// ours to clean up. Best effort and logged by the store.
	packs.RemoveItemFiles(ctx, c.media, id)
	if removed {
		fmt.Fprintf(c.out, "  unpublished %s\n", id)
	} else {
		fmt.Fprintf(c.out, "  %s was not live; removed its unfinished publish\n", id)
	}
	return nil
}

func runPublishPack(ctx context.Context, c *Console, args []string) error {
	if len(args) == 0 {
		fmt.Fprintln(c.out, "  usage: publish-pack <folder>")
		fmt.Fprintln(c.out, "  the folder holds pack.json and, for a sound pack, a sounds/ folder")
		return nil
	}
	dir := strings.Trim(strings.Join(args, " "), `"`)
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("read %q: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is a file — publish-pack takes the pack's FOLDER", dir)
	}

	manifestRaw, err := os.ReadFile(filepath.Join(dir, "pack.json"))
	if err != nil {
		return fmt.Errorf("read pack.json: %w", err)
	}
	var manifest struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return fmt.Errorf("pack.json is not valid JSON: %w", err)
	}
	if manifest.ID == "" || manifest.Name == "" {
		return fmt.Errorf("pack.json needs at least an id and a name")
	}

	assets, err := readPackAssets(dir)
	if err != nil {
		return err
	}

	store := c.media
	if store == nil && len(assets) > 0 {
		return fmt.Errorf("this pack ships assets but no media store is configured")
	}
	staged := make([]packs.StagedFile, 0, len(assets))
	var total int64
	for _, a := range assets {
		staged = append(staged, packs.StagedFile{Path: a.path, ContentType: a.contentType, Data: a.data})
		total += int64(len(a.data))
	}

	// The bundle IS pack.json — the theme vars live inside it. Stored verbatim.
	// The staged publish in this one process: files are put into a set of their
	// own and the last one commits and announces (through the commit's own
	// transaction, so the HTTP server's listener pushes it though this console has
	// no hub). Nothing half-published is ever live. The console's own per-file cap
	// (packs.AssetLimit, which readPackAssets also enforces) is passed through.
	if err := packs.PublishStaged(ctx, c.pool, store, packs.BundleInfo{
		ID: manifest.ID, Name: manifest.Name, Version: manifest.Version,
	}, manifestRaw, staged, packs.AssetLimit); err != nil {
		return err
	}

	// PublishStaged returns nil only once the version is live.
	fmt.Fprintf(c.out, "  published %s (%s) %s — live\n", manifest.Name, manifest.ID, manifest.Version)
	if len(staged) > 0 {
		fmt.Fprintf(c.out, "  %d file(s) — %s\n", len(staged), humanBytes(total))
	}
	return nil
}

// readPackAssets collects sounds/** from a pack folder. Unlike a game, a pack has
// NO source — pack.json is the whole bundle — so everything else is an asset (or
// ignored). A top-level wallpaper.* used to be collected too; packs don't carry
// backgrounds any more, so it is skipped like any other stray file.
func readPackAssets(dir string) ([]pendingAsset, error) {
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
		if rel == "pack.json" {
			return nil // the bundle, carried separately
		}

		// Only sounds/** is meaningful. Anything else (a readme, a source .psd,
		// a leftover wallpaper) is skipped rather than uploaded.
		if !strings.HasPrefix(rel, "sounds/") {
			return nil
		}
		if !packs.ValidAssetPath(rel) {
			return fmt.Errorf("asset path %q is not allowed", rel)
		}
		if info.Size() > packs.AssetLimit {
			return fmt.Errorf("asset %s is %s; the limit is %s", rel, humanBytes(info.Size()), humanBytes(packs.AssetLimit))
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		assets = append(assets, pendingAsset{path: rel, contentType: sniffContentType(rel, data), data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return assets, nil
}
