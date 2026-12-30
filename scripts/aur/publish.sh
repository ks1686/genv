#!/usr/bin/env bash
# Update the AUR packages in this directory to a version that is already released on GitHub.
# Usage: scripts/aur/publish.sh VERSION [--dry-run]
#
# Runs on the machine that makes the release, not in CI. RELEASE_AGENT is the socket of an
# SSH agent that holds the release key; the private key is never a file or a CI secret.
# Running it again is safe: a package that already has this version is left alone.
set -euo pipefail

PROJECT="genv"
REPO="https://github.com/ks1686/${PROJECT}"
PUBLIC_KEY="${RELEASE_PUBLIC_KEY:-$HOME/.ssh/peapod_release.pub}"

die() {
	echo "aur: $*" >&2
	exit 1
}

version="${1:-}"
version="${version#v}"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "usage: scripts/aur/publish.sh X.Y.Z [--dry-run] (stable versions only)"
push_args=()
case "${2:-}" in
"") ;;
--dry-run) push_args=(--dry-run) ;;
*) die "unknown option: $2" ;;
esac
[[ -S "${RELEASE_AGENT:-}" ]] || die "RELEASE_AGENT is not the socket of an SSH agent"
[[ -r "$PUBLIC_KEY" ]] || die "missing public key: $PUBLIC_KEY"

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/aur-publish.XXXXXX")"
trap 'rm -rf "$work"' EXIT

# The AUR's host key is pinned in known_hosts. IPv4 only: over IPv6 some networks get a
# "down due to maintenance" banner while IPv4 works.
cat >"$work/ssh_config" <<SSH
Host aur.archlinux.org
  User aur
  AddressFamily inet
  BatchMode yes
  ConnectTimeout 30
  IdentityAgent "$RELEASE_AGENT"
  IdentityFile "$PUBLIC_KEY"
  IdentitiesOnly yes
  StrictHostKeyChecking yes
  GlobalKnownHostsFile /dev/null
  UserKnownHostsFile "$here/known_hosts"
SSH
export GIT_SSH_COMMAND="ssh -F '$work/ssh_config'"
export GIT_TERMINAL_PROMPT=0

# aur.archlinux.org often drops connections.
retry() {
	local attempt
	for attempt in 1 2 3 4 5; do
		if "$@"; then return 0; fi
		[[ "$attempt" == 5 ]] && return 1
		echo "aur: attempt $attempt failed, trying again" >&2
		sleep $((attempt * 5))
	done
}

clone() {
	rm -rf "$2"
	git clone -q "ssh://aur@aur.archlinux.org/$1.git" "$2"
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}

checksum() {
	local sum
	sum="$(awk -v name="${PROJECT}_${version}_linux_$1.tar.gz" '$2 == name {print $1}' "$work/checksums.txt")"
	[[ "$sum" =~ ^[0-9a-f]{64}$ ]] || die "no checksum for linux $1 in the release"
	printf '%s' "$sum"
}

# With --retry, the curl of macOS can return 0 for a 404, so look for the file as well.
fetch() {
	curl -fsSL --retry 3 "$1" -o "$2" && [[ -s "$2" ]]
}

fetch "$REPO/releases/download/v$version/checksums.txt" "$work/checksums.txt" ||
	die "v$version is not released on GitHub yet"
amd64="$(checksum amd64)"
arm64="$(checksum arm64)"
source_sum=""
if grep -q '@SHA256_SOURCE@' "$here"/*/PKGBUILD; then
	fetch "$REPO/archive/refs/tags/v$version.tar.gz" "$work/source.tar.gz" || die "could not fetch the source of v$version"
	source_sum="$(sha256_of "$work/source.tar.gz")"
fi

fill() {
	sed -e "s/@VERSION@/$version/g" -e "s/@SHA256_AMD64@/$amd64/g" \
		-e "s/@SHA256_ARM64@/$arm64/g" -e "s/@SHA256_SOURCE@/$source_sum/g" "$1" >"$2"
	if grep -q '@[A-Z0-9_]*@' "$2"; then die "unfilled value in $2"; fi
}

# Prepare every package before anything is pushed.
packages=()
for dir in "$here"/*/; do
	package="$(basename "$dir")"
	retry clone "$package" "$work/$package" || die "could not clone $package"
	current="$(sed -n 's/^pkgver=//p' "$work/$package/PKGBUILD")"
	newest="$(printf '%s\n%s\n' "$current" "$version" | sort -V | tail -n 1)"
	[[ "$newest" == "$version" ]] || die "$package is already at $current, newer than $version"
	# Leave a published version alone, so a later pkgrel with a packaging fix is not undone.
	if [[ "$current" == "$version" && ${#push_args[@]} -eq 0 ]]; then
		echo "$package: already at $version"
		continue
	fi
	fill "$dir/PKGBUILD" "$work/$package/PKGBUILD"
	fill "$dir/SRCINFO" "$work/$package/.SRCINFO"
	packages+=("$package")
done

for package in ${packages[@]+"${packages[@]}"}; do
	cd "$work/$package"
	git add PKGBUILD .SRCINFO
	if ! git diff --cached --quiet; then
		git -c user.name="Pea Pod" -c user.email="k.smires101@peapod.fyi" -c commit.gpgsign=false \
			commit -q -m "Update to $version"
	fi
	retry git push -q ${push_args[@]+"${push_args[@]}"} origin HEAD:master || die "could not push $package"
	echo "$package: $version ${push_args[*]:+(dry run, nothing pushed)}"
done
