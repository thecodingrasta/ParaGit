package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"paragit/internal/testutil"
)

// BenchmarkLaneLifecycle and BenchmarkLaneLifecycleWorktree time lane create,
// status, review/merge, and destroy on synthetic repositories. Both skip unless
// PARAGIT_BENCH_FILES is set, so the normal suite stays fast:
//
//	PARAGIT_BENCH_FILES=4000 go test ./internal/workspace -run '^$' -bench BenchmarkLaneLifecycle -benchmem -benchtime=2x
//
// Set PARAGIT_BENCH_PACK=1 to pack repository objects before timing (real
// repositories are mostly packed rather than loose). Point TMPDIR/TEMP at the
// filesystem under test (ext4, NTFS, a /mnt/c drive). PARAGIT_BENCH_LANE_ROOT
// places lanes on a different filesystem from the repository.
func BenchmarkLaneLifecycle(b *testing.B) {
	benchmarkLaneLifecycle(b, false)
}

func BenchmarkLaneLifecycleWorktree(b *testing.B) {
	benchmarkLaneLifecycle(b, true)
}

func benchmarkLaneLifecycle(b *testing.B, worktree bool) {
	count, _ := strconv.Atoi(os.Getenv("PARAGIT_BENCH_FILES"))
	if count == 0 {
		b.Skip("set PARAGIT_BENCH_FILES to run the large-repository lifecycle benchmark")
	}
	ctx := context.Background()
	r := testutil.NewRepository(b)
	body := strings.Repeat("// representative source line\n", 500)
	for n := 0; n < count; n++ {
		r.Write(fmt.Sprintf("src/p%03d/f%04d.cs", n%80, n), fmt.Sprintf("// %d\n", n)+body)
	}
	r.Commit("synthetic large repository")
	if os.Getenv("PARAGIT_BENCH_PACK") == "1" {
		// Real repositories are mostly packed; loose objects cost one file read each.
		r.Git("gc", "--quiet", "--prune=now")
	}
	laneRoot := filepath.Join(r.Parent, "lanes")
	if override := os.Getenv("PARAGIT_BENCH_LANE_ROOT"); override != "" {
		laneRoot = filepath.Join(override, filepath.Base(r.Parent))
	}
	e, err := New(ctx, r.Path, laneRoot)
	if err != nil {
		b.Fatal(err)
	}
	var createTotal, statusTotal, reviewTotal, destroyTotal time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		name := fmt.Sprintf("bench%d", i)
		started := time.Now()
		created, createErr := e.Create(ctx, name, CreateOptions{AllowTempRoot: true, All: true}, false)
		if createErr != nil {
			b.Fatal(createErr)
		}
		createTotal += time.Since(started)

		started = time.Now()
		if _, err = e.Status(ctx, name); err != nil {
			b.Fatal(err)
		}
		statusTotal += time.Since(started)

		b.StopTimer()
		if err = os.WriteFile(filepath.Join(created.Workspace.Path, "src", "p000", "f0000.cs"), []byte("changed\n"), 0644); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()

		started = time.Now()
		if _, err = e.Merge(ctx, name, MergeOptions{Worktree: worktree}, false); err != nil {
			b.Fatal(err)
		}
		reviewTotal += time.Since(started)

		started = time.Now()
		if _, err = e.Destroy(ctx, name, true, false); err != nil {
			b.Fatal(err)
		}
		destroyTotal += time.Since(started)
	}
	b.ReportMetric(createTotal.Seconds()/float64(b.N), "create-s/op")
	b.ReportMetric(statusTotal.Seconds()/float64(b.N), "status-s/op")
	b.ReportMetric(reviewTotal.Seconds()/float64(b.N), "review-s/op")
	b.ReportMetric(destroyTotal.Seconds()/float64(b.N), "destroy-s/op")
}
