package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/zoctl/everything/internal/gc"
)

// cacheMax returns the cache's size limit: $EVERYTHING_CACHE_SIZE, else
// gc.DefaultMax.
func cacheMax() (int64, error) {
	s := os.Getenv("EVERYTHING_CACHE_SIZE")
	if s == "" {
		return gc.DefaultMax, nil
	}
	n, err := gc.ParseSize(s)
	if err != nil {
		return 0, fmt.Errorf("EVERYTHING_CACHE_SIZE: %w", err)
	}
	return n, nil
}

// cacheMaxAge returns how long a cache entry stays unused:
// $EVERYTHING_CACHE_AGE, else gc.DefaultMaxAge.
func cacheMaxAge() (time.Duration, error) {
	s := os.Getenv("EVERYTHING_CACHE_AGE")
	if s == "" {
		return gc.DefaultMaxAge, nil
	}
	d, err := gc.ParseAge(s)
	if err != nil {
		return 0, fmt.Errorf("EVERYTHING_CACHE_AGE: %w", err)
	}
	return d, nil
}

// autoGC trims the cache in dir to its limit when that hasn't been done
// in the last hour, after a command that adds to it. It says so only
// when it removed something.
func (a *app) autoGC(dir string) {
	now := time.Now()
	if !gc.Due(dir, now) {
		return
	}
	max, err := cacheMax()
	if err != nil {
		fmt.Fprintln(a.stderr, "everything: warning:", err)
		return
	}
	age, err := cacheMaxAge()
	if err != nil {
		fmt.Fprintln(a.stderr, "everything: warning:", err)
		return
	}
	res, err := gc.Run(dir, gc.Options{Max: max, MaxAge: age, Keep: gc.Keep, Now: now})
	if errors.Is(err, gc.ErrBusy) {
		return
	}
	if err != nil {
		fmt.Fprintln(a.stderr, "everything: warning: gc:", err)
		return
	}
	if len(res.Removed) > 0 {
		fmt.Fprintf(a.stderr, "everything: gc: removed %d cache entries, %s; %s left\n",
			len(res.Removed), gc.FormatSize(res.Freed), gc.FormatSize(res.Left))
	}
}

func (a *app) gc(args []string) int {
	fs := a.flags("gc", "[-size n] [-age d] [-n] [-v]", `Removes the entries of the cache not used in a while, then the least
recently used until it's no bigger than its limit: blobs, action
results, toolchains, their caches, the Go module cache. What was used in
the last hour stays, as builds running now may need it, and so do
leftovers of dead builds younger than a day. build, test, fetch and lock
do the same at most once an hour. The limit is -size, else
$EVERYTHING_CACHE_SIZE, else 10G; the age -age, else
$EVERYTHING_CACHE_AGE, else 30d. off is no limit.`)
	size := fs.String("size", "", "the size limit, like 10G, 500M or 0 (all but the last hour's)")
	maxAge := fs.String("age", "", "how long an entry stays unused, like 30d or 12h")
	dry := fs.Bool("n", false, "remove nothing; print what would go")
	verbose := fs.Bool("v", false, "print each entry removed")
	rest, err := parse(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(rest) > 0 {
		fs.Usage()
		return 2
	}
	max, err := cacheMax()
	if *size != "" {
		max, err = gc.ParseSize(*size)
	}
	if err != nil {
		return a.fail(err)
	}
	age, err := cacheMaxAge()
	if *maxAge != "" {
		age, err = gc.ParseAge(*maxAge)
	}
	if err != nil {
		return a.fail(err)
	}
	dir, err := cacheDir()
	if err != nil {
		return a.fail(err)
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(a.stdout, "%s: no cache\n", dir)
		return 0
	}
	res, err := gc.Run(dir, gc.Options{Max: max, MaxAge: age, Keep: gc.Keep, DryRun: *dry})
	if err != nil {
		return a.fail(err)
	}
	verb := "removed"
	if *dry {
		verb = "would remove"
	}
	if *verbose || *dry {
		for _, e := range res.Removed {
			fmt.Fprintf(a.stdout, "%-12s %10s  %s\n", verb, gc.FormatSize(e.Size), e.Path)
		}
	}
	fmt.Fprintf(a.stdout, "%s: %s, limit %s, unused %s; %s %d entries, %s; %s left\n", dir,
		gc.FormatSize(res.Size), gc.FormatSize(res.Max), gc.FormatAge(res.MaxAge),
		verb, len(res.Removed), gc.FormatSize(res.Freed), gc.FormatSize(res.Left))
	if res.Max >= 0 && res.Left > res.Max {
		fmt.Fprintln(a.stdout, "the rest was used in the last hour")
	}
	return 0
}
