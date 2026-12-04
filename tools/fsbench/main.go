// Command fsbench times the filesystem calls a lane operation is made of
// (create, write, fsync, stat, read, chmod, rename, mkdir, remove, and os.Root
// depth-8 traversal) at 1, 4, 16 and 32 workers, so a slow directory can be
// diagnosed on the machine that has it:
//
//	go run ./tools/fsbench /mnt/c/Users/me/scratch
//	go run ./tools/fsbench ~/scratch
//
// It creates a directory under the path it is given and removes it afterwards.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

func run(name string, n, workers int, op func(i int) error) {
	var wg sync.WaitGroup
	var ready sync.WaitGroup
	var firstErr error
	var mu sync.Mutex
	var completed atomic.Int64
	gate := make(chan struct{})
	next := make(chan int, n)
	for i := 0; i < n; i++ {
		next <- i
	}
	close(next)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		ready.Add(1)
		go func() {
			defer wg.Done()
			ready.Done()
			<-gate
			for i := range next {
				if err := op(i); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
				completed.Add(1)
			}
		}()
	}
	ready.Wait()
	start := time.Now()
	close(gate)
	wg.Wait()
	elapsed := time.Since(start)
	totalMs := float64(elapsed.Microseconds()) / 1000
	if firstErr != nil {
		fmt.Printf("%-34s workers=%-2d      N/A ms/op  (%6.0f ms total) ERR (%d/%d): %v\n", name, workers, totalMs, completed.Load(), n, firstErr)
		return
	}
	fmt.Printf("%-34s workers=%-2d %8.3f ms/op  (%6.0f ms total)\n", name, workers, totalMs/float64(n), totalMs)
}

func benchmarkOSRootDepth8(n, workers int, base string, body []byte) {
	rootDir := filepath.Join(base, "root-depth8")
	deepRel := filepath.Join("d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8")
	if err := os.MkdirAll(filepath.Join(rootDir, deepRel), 0o755); err != nil {
		fmt.Printf("%-34s workers=%-2d      N/A ms/op  ERR setup: %v\n", "osroot depth-8 setup", workers, err)
		return
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		fmt.Printf("%-34s workers=%-2d      N/A ms/op  ERR open root: %v\n", "osroot depth-8 open", workers, err)
		return
	}
	defer root.Close()
	relPath := func(i int) string {
		return filepath.Join(deepRel, fmt.Sprintf("f%d", i))
	}
	run("osroot depth-8 create+write4K", n, workers, func(i int) error {
		f, err := root.OpenFile(relPath(i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err = f.Write(body); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	})
	run("osroot depth-8 lstat", n, workers, func(i int) error {
		_, err := root.Lstat(relPath(i))
		return err
	})
	run("osroot depth-8 remove", n, workers, func(i int) error {
		return root.Remove(relPath(i))
	})
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: fsbench DIRECTORY (a scratch directory is created inside it and removed)")
		os.Exit(2)
	}
	dir := filepath.Join(os.Args[1], fmt.Sprintf("paragit-fsbench-%d", os.Getpid()))
	n := 500
	body := make([]byte, 4096)
	for i := range body {
		body[i] = 'a'
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	for _, workers := range []int{1, 4, 16, 32} {
		sub := filepath.Join(dir, fmt.Sprintf("w%d", workers))
		_ = os.MkdirAll(sub, 0o755)
		q := func(prefix string, i int) string { return filepath.Join(sub, fmt.Sprintf("%s%d", prefix, i)) }
		fmt.Println("---")
		run("create+write4K+close", n, workers, func(i int) error { return os.WriteFile(q("a", i), body, 0o644) })
		run("create+write4K+fsync+close", n, workers, func(i int) error {
			f, err := os.OpenFile(q("b", i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			if _, err = f.Write(body); err != nil {
				return err
			}
			if err = f.Sync(); err != nil {
				return err
			}
			return f.Close()
		})
		run("create empty+close", n, workers, func(i int) error {
			f, err := os.OpenFile(q("e", i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			return f.Close()
		})
		run("lstat", n, workers, func(i int) error { _, err := os.Lstat(q("a", i)); return err })
		run("open+read4K+close", n, workers, func(i int) error { _, err := os.ReadFile(q("a", i)); return err })
		run("chmod", n, workers, func(i int) error { return os.Chmod(q("a", i), 0o600) })
		now := time.Now()
		run("chtimes", n, workers, func(i int) error { return os.Chtimes(q("a", i), now, now) })
		run("rename", n, workers, func(i int) error { return os.Rename(q("a", i), q("r", i)) })
		run("mkdir", n/5, workers, func(i int) error { return os.Mkdir(q("d", i), 0o755) })
		run("remove file", n, workers, func(i int) error { return os.Remove(q("r", i)) })
		benchmarkOSRootDepth8(n, workers, sub, body)
	}
}
