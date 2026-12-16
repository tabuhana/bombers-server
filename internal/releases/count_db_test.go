package releases

import (
	"context"
	"testing"

	"github.com/tabuhana/bombers-server/internal/dbtest"
)

// Needs a real Postgres (skips without one); `bombers update` runs it.

func TestDBCountOnlyReleasesWithAStoredInstaller(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()

	items, bytes, err := Count(ctx, pool)
	if err != nil || items != 0 || bytes != 0 {
		t.Fatalf("empty: %d, %d, %v", items, bytes, err)
	}

	// 0.1.0 and 0.1.1 have their installers; 0.1.2 was published but its bytes
	// never arrived, so it has no file.
	for _, v := range []string{"0.1.0", "0.1.1", "0.1.2"} {
		if _, err := Upsert(ctx, pool, Record{Version: v, Signature: "sig", Artifact: "setup-" + v + ".exe"}); err != nil {
			t.Fatalf("upsert %s: %v", v, err)
		}
	}
	if err := SetArtifact(ctx, pool, "0.1.0", "setup-0.1.0.exe", "application/octet-stream", 1000); err != nil {
		t.Fatal(err)
	}
	if err := SetArtifact(ctx, pool, "0.1.1", "setup-0.1.1.exe", "application/octet-stream", 234); err != nil {
		t.Fatal(err)
	}

	items, bytes, err = Count(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if items != 2 || bytes != 1234 {
		t.Fatalf("got %d items, %d bytes; want 2, 1234", items, bytes)
	}
}
