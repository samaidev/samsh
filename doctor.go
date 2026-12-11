package main

import (
	"context"
	"fmt"
	"github.com/samaidev/samsh/samshcore"
	"os"
	"runtime"
	"strings"
	"time"
)

// cmdDoctor prints environment facts and runs a tiny self-benchmark so a user
// can see in ~1 second why fastsh-style runners matter.
func cmdDoctor(args []string) int {
	verbose := true
	if q, _ := samshcore.HasFlag(args, "q"); q {
		verbose = false
	}

	fmt.Printf("samsh %s\n", version)
	fmt.Printf("go:      %s\n", runtime.Version())
	fmt.Printf("os/arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Printf("cpus:    %d\n", runtime.NumCPU())

	r := samshcore.NewRunner(samshcore.Options{})
	fmt.Printf("pwd:     %s\n", r.Cwd())
	fmt.Printf("root:    %s (filesystem fence)\n", r.Root)
	fmt.Printf("timeout: %s\n", r.Timeout)
	fmt.Printf("builtins: %d\n", samshcore.BuiltinCount())
	fmt.Printf("no-builtin override: %q\n", os.Getenv("SAMSH_NO_BUILTIN"))
	fmt.Printf("fetch ttl: %s\n", samshcore.EnvOr("SAMSH_FETCH_TTL", "3600"))

	fmt.Println("\n" + samshcore.ShellHint())

	fmt.Println("\ndetected clients:")
	found := 0
	for _, c := range detectClients() {
		if c.Present {
			found++
			fmt.Printf("  [x] %-22s %s\n", c.ID, c.ConfigPath)
		} else if verbose {
			fmt.Printf("  [ ] %-22s (not configured)\n", c.ID)
		}
	}
	if found == 0 {
		fmt.Println("  none configured — run `samsh install`")
	}

	if !verbose {
		return 0
	}

	fmt.Println("\nself benchmark (median of N):")
	ctx := context.Background()

	// 1. builtin echo
	ms := benchN(200, func() { r.Run(ctx, "echo ok") })
	fmt.Printf("  echo (builtin)          %8.3f ms\n", ms)

	// 2. builtin pwd
	ms = benchN(200, func() { r.Run(ctx, "pwd") })
	fmt.Printf("  pwd (builtin)           %8.3f ms\n", ms)

	// 3. external process, for contrast
	probe := "true"
	if samshcore.IsWindows() {
		probe = "cmd /c exit"
	}
	ms = benchN(5, func() { r.Run(ctx, probe) })
	fmt.Printf("  %-22s %8.3f ms (one process spawn)\n", "external "+probe, ms)

	// 4. tree walk + grep over the working directory
	start := time.Now()
	files, _ := r.CachedTree(".")
	first := time.Since(start)
	start = time.Now()
	r.CachedTree(".")
	warm := time.Since(start)
	fmt.Printf("  tree walk              %8.3f ms cold / %.3f ms warm (%d files)\n",
		float64(first.Microseconds())/1000, float64(warm.Microseconds())/1000, len(files))

	fmt.Println("\nNote: a fresh `sh -c` per command costs ~100+ ms on Windows; samsh pays it once.")
	fmt.Println("Next: samsh install --dry-run  then  samsh install")
	return 0
}

func benchN(n int, fn func()) float64 {
	// Warm up once so allocations are not counted.
	fn()
	start := time.Now()
	for i := 0; i < n; i++ {
		fn()
	}
	return float64(time.Since(start).Microseconds()) / 1000.0 / float64(n)
}

func mustYAMLLine(s string) string {
	return strings.TrimSpace(s)
}
