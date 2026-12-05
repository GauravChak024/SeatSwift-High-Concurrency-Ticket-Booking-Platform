// Command safeguards checks that the tests would notice if a safeguard went
// missing. It copies the module, removes one safeguard at a time, and runs the
// tests that should object. A removal nobody notices is a hole in the tests.
//
//	go run ./scripts/safeguards [name filter]
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"
)

type removal struct {
	name     string
	file     string
	old, new string
	// also is a second edit, for when two safeguards cover each other and only
	// losing both should matter.
	also [2]string
	// pkg and run pick the tests that should fail. The run repeats a few times,
	// because a race only shows when the timing is right.
	pkg, run string
}

func main() {
	filter := ""
	if len(os.Args) > 1 {
		filter = os.Args[1]
	}

	var missed atomic.Int32
	var group errgroup.Group
	group.SetLimit(4)
	for _, r := range removals {
		if !strings.Contains(r.name, filter) {
			continue
		}
		group.Go(func() error {
			caught, detail, err := try(r)
			switch {
			case err != nil:
				return fmt.Errorf("%s: %w", r.name, err)
			case caught:
				fmt.Printf("caught  %-55s %s\n", r.name, detail)
			default:
				missed.Add(1)
				fmt.Printf("MISSED  %s\n", r.name)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if missed.Load() > 0 {
		os.Exit(1)
	}
}

// baseline runs tests with nothing removed, once for each set. If they already
// fail, a failure after a removal proves nothing.
var baseline = struct {
	sync.Mutex
	runs map[string]func() error
}{runs: map[string]func() error{}}

func passesUntouched(r removal) error {
	baseline.Lock()
	check, ok := baseline.runs[r.pkg+" "+r.run]
	if !ok {
		check = sync.OnceValue(func() error {
			output, err := exec.Command("go", "test", "-timeout=120s", "-run="+r.run, r.pkg).CombinedOutput()
			if err != nil {
				return fmt.Errorf("tests fail before anything is removed:\n%s", output)
			}
			return nil
		})
		baseline.runs[r.pkg+" "+r.run] = check
	}
	baseline.Unlock()
	return check()
}

func try(r removal) (caught bool, detail string, err error) {
	if err := passesUntouched(r); err != nil {
		return false, "", err
	}

	dir, err := os.MkdirTemp("", "safeguard-")
	if err != nil {
		return false, "", err
	}
	defer os.RemoveAll(dir)
	for _, part := range []string{"go.mod", "go.sum", "cmd", "internal", "migrations", "test"} {
		if err := copyTree(part, filepath.Join(dir, part)); err != nil && !os.IsNotExist(err) {
			return false, "", err
		}
	}

	path := filepath.Join(dir, r.file)
	source, err := os.ReadFile(path)
	if err != nil {
		return false, "", err
	}
	for _, change := range [][2]string{{r.old, r.new}, r.also} {
		if change[0] == "" {
			continue
		}
		if n := bytes.Count(source, []byte(change[0])); n != 1 {
			return false, "", fmt.Errorf("found %d times in %s, want once: %s", n, r.file, change[0])
		}
		source = bytes.Replace(source, []byte(change[0]), []byte(change[1]), 1)
	}
	if err := os.WriteFile(path, source, 0o644); err != nil {
		return false, "", err
	}

	build := exec.Command("go", "vet", r.pkg)
	build.Dir = dir
	if output, err := build.CombinedOutput(); err != nil {
		return false, "", fmt.Errorf("does not compile without it:\n%s", output)
	}

	tests := exec.Command("go", "test", "-count=5", "-failfast", "-timeout=120s", "-run="+r.run, r.pkg)
	tests.Dir = dir
	output, err := tests.CombinedOutput()
	if err == nil {
		return false, "", nil
	}
	for line := range strings.Lines(string(output)) {
		if strings.Contains(line, "--- FAIL") || strings.HasPrefix(line, "panic:") {
			detail = strings.TrimSpace(line)
		}
	}
	return true, detail, nil
}

func copyTree(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.CopyFS(to, os.DirFS(from))
	}
	raw, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, raw, 0o644)
}
