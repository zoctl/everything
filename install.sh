#!/bin/sh
# Installs everything from a GitHub release: the latest, or the tag in
# EVERYTHING_VERSION (v0.1.0). The binary is checked against the
# release's checksums.txt and goes in ~/.local/bin, or
# EVERYTHING_INSTALL_DIR. While the repository is private this needs gh,
# signed in to an account that can read it; without gh it uses curl,
# which only works once it's public. With no binary for this machine, it
# builds the same tag from source with Go.
set -eu
repo=zoctl/everything
name=everything
pkg=./cmd/everything
built="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64"
tag=${EVERYTHING_VERSION:-}
dir=${EVERYTHING_INSTALL_DIR:-$HOME/.local/bin}

fail() { echo "$name install: $*" >&2; exit 1; }
if command -v gh >/dev/null 2>&1; then gh=1
elif command -v curl >/dev/null 2>&1; then gh=
else fail "needs gh or curl"
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' 0
trap 'exit 1' INT TERM

os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$os" in linux|darwin) ;; *) fail "unsupported OS: $os" ;; esac
case "$(uname -m)" in
x86_64|amd64) arch=amd64 ;;
aarch64|arm64) arch=arm64 ;;
*) arch=$(uname -m) ;;
esac

if [ -z "$tag" ]; then
	if [ -n "$gh" ]; then
		tag=$(gh release view -R "$repo" --json tagName -q .tagName) || fail "couldn't find the latest release"
	else
		url=$(curl -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest") ||
			fail "couldn't find the latest release"
		prefix="https://github.com/$repo/releases/tag/"
		case "$url" in "$prefix"*) tag=${url#"$prefix"} ;; *) fail "no release yet" ;; esac
	fi
fi
case "$tag" in v[0-9]*) ;; *) fail "not a release tag: $tag" ;; esac
case "$tag" in *[!a-zA-Z0-9.-]*) fail "not a release tag: $tag" ;; esac

# fetch file: downloads one file of the release into $tmp.
fetch() {
	if [ -n "$gh" ]; then
		gh release download "$tag" -R "$repo" -p "$1" -D "$tmp" >/dev/null
	else
		curl -fsSL -o "$tmp/$1" "https://github.com/$repo/releases/download/$tag/$1"
	fi
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"
	elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1"
	else fail "needs sha256sum or shasum"
	fi
}

case " $built " in
*" $os/$arch "*)
	asset="$name-$os-$arch"
	fetch "$asset" || fail "couldn't download $asset of $tag"
	fetch checksums.txt || fail "couldn't download checksums.txt of $tag"
	want=""
	while read -r digest file extra; do
		[ "$file" = "$asset" ] || continue
		[ -z "$want" ] && [ -z "$extra" ] || fail "checksums.txt lists $asset twice"
		[ "${#digest}" -eq 64 ] || fail "bad checksum for $asset"
		case "$digest" in *[!0-9a-f]*) fail "bad checksum for $asset" ;; esac
		want=$digest
	done <"$tmp/checksums.txt"
	[ -n "$want" ] || fail "checksums.txt has no $asset"
	got=$(sha256 "$tmp/$asset")
	[ "${got%% *}" = "$want" ] || fail "$asset doesn't match checksums.txt; nothing was installed"
	mv "$tmp/$asset" "$tmp/$name"
	;;
*)
	command -v go >/dev/null 2>&1 || fail "no $name binary for $os/$arch: install Go to build it from source"
	if [ -n "$gh" ]; then
		gh api "repos/$repo/tarball/$tag" >"$tmp/source.tar.gz" || fail "couldn't download the source of $tag"
	else
		curl -fsSL -o "$tmp/source.tar.gz" "https://github.com/$repo/archive/refs/tags/$tag.tar.gz" ||
			fail "couldn't download the source of $tag"
	fi
	mkdir "$tmp/source"
	tar -xzf "$tmp/source.tar.gz" -C "$tmp/source" --strip-components=1
	(cd "$tmp/source" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$tag" -o "$tmp/$name" "$pkg")
	;;
esac

mkdir -p "$dir"
install -m 0755 "$tmp/$name" "$dir/$name"
echo "installed $dir/$name ($tag)"
case ":$PATH:" in *:"$dir":*) ;; *) echo "note: $dir isn't on your PATH" >&2 ;; esac
