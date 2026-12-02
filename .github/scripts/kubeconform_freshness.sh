#!/usr/bin/env bash
# Compare the kubeconform pin declared in kubeconform_pin_test.go with the
# latest release published upstream.
#
# kubeconform is the only validator of manifests/ and CI runs it as a
# hand-pinned third-party image inside a `run:` step. No dependency automation
# covers that reference: Dependabot's docker ecosystem reads base images out of
# the repository build file, and its github-actions ecosystem reads `uses:`
# steps, so an image a workflow runs is never bumped. The Go pin check keeps the
# declared version and the workflow tag equal to each other, and two
# declarations can agree on an old release forever; this script is the routine
# that surfaces the drift.
#
# It runs from .github/workflows/kubeconform-freshness.yml on a weekly schedule,
# and always fails closed: an unreadable declaration, a release feed that cannot
# be read, and a tag that is not a strict vX.Y.Z all fail the job instead of
# reading as "up to date". Its comparison logic is exercised offline against a
# stub curl by kubeconform_freshness_test.go, which `go test -count=1 ./...`
# runs on every pull request, so the routine cannot be deleted or emptied
# without a failing test.
#
# Usage: kubeconform_freshness.sh [pin-file]
set -euo pipefail

pin_file="${1:-kubeconform_pin_test.go}"
releases_url="https://github.com/yannh/kubeconform/releases/latest"

# The declaration is the single source of the validator version, so a missing or
# floating value is an error rather than "nothing to compare". Both Go spellings
# count: a top-level `const kubeconformVersion = "vX.Y.Z"` and the indented entry
# of a const block, with or without an explicit string type, so the routine reads
# the declaration wherever the constant lives.
declared="$(sed -nE 's/^[[:space:]]*(const[[:space:]]+)?kubeconformVersion([[:space:]]+[A-Za-z_][A-Za-z0-9_]*)?[[:space:]]*=[[:space:]]*"(v[0-9]+\.[0-9]+\.[0-9]+)".*/\3/p' "$pin_file" | head -n 1)"
if [ -z "$declared" ]; then
  echo "no kubeconformVersion declaration found in $pin_file" >&2
  exit 1
fi

# A redirect to /releases/tag/<tag> is the current release, so the tag can be
# read without a JSON parser and without a registry credential.
if ! resolved="$(curl -fsSL -o /dev/null -w '%{url_effective}' "$releases_url")"; then
  echo "could not read the latest kubeconform release from $releases_url" >&2
  exit 1
fi
latest="$(printf '%s\n' "$resolved" | sed -nE 's#.*/tag/(v[0-9]+\.[0-9]+\.[0-9]+)$#\1#p')"
if [ -z "$latest" ]; then
  echo "could not read a vX.Y.Z release tag from $releases_url (resolved to '$resolved')" >&2
  exit 1
fi

echo "kubeconform pinned at $declared, latest upstream release $latest"
if [ "$latest" != "$declared" ]; then
  echo "kubeconform is pinned to $declared but $latest is the current release: bump kubeconformVersion in $pin_file and the validator image tag in the CI manifest gate in the same change, so manifests/ are validated by the current release" >&2
  exit 1
fi
echo "the pinned kubeconform release is current"
