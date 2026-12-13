# The cache

The cache is `$EVERYTHING_CACHE`, else `everything` in the user cache
directory, shared by every workspace. It holds blobs (`cas/`), action
results (`ac/`), unpacked toolchains (`toolchains/`) and their caches
(`caches/`, `GOCACHE` for go), toolchain archives a remote worker was
sent (`archives/`), repos fetched from git (`repos/`), the Go module
cache (`gomod/`) and each workspace's scan of its Go files (`scan/`),
and a `CACHEDIR.TAG`, so
backup tools that know it leave it out, and so does the loader when the
cache is in a workspace.

Using any of them marks it used (an action marks its
toolchains, their caches and the module cache), and `build`, `test`,
`fetch` and `lock` trim the cache at most once an hour: first what
hasn't been used in its age limit, then the least recently used until
it fits its size limit, a blob, an action result, a scan, or a whole
toolchain, its caches, an archive, a repo's commit or the module cache
at a time. What was used in
the last hour stays at any limit, since a build running beside it may
still need it, and what dead builds left in `tmp/` and `sandbox/` goes
after a day. Nothing breaks when an entry goes: an action whose results
are gone runs again, and the rest is fetched or made again. go trims
its own `GOCACHE` of what it hasn't used in five days.

## Limits

```
EVERYTHING_CACHE_SIZE   10G by default: 500M, 1.5GiB, bytes, or off
EVERYTHING_CACHE_AGE    30d by default: 12h, 90m, or off
```

The size is counted in the blocks the files take on disk. The age limit
means the toolchains an upgrade left behind go after a month.
`everything gc` trims it now: `-size` and `-age` for other limits
(`-size 0` leaves only the last hour's), `-n` to print what would go,
`-v` to print what went. Outs hard-linked into a workspace's
`.everything/out` keep their blob's space until `clean` removes them.
The module cache goes whole, since what was downloaded for a `go.sum`
is all there or not at all.

A remote cache shares results between machines
([remote.md](remote.md)). Its server and workers keep directories of
their own, laid out and trimmed like this one.
