#!/usr/bin/env bash
# GoReleaser runs this for every program that it built, before it publishes
# anything. A published release cannot be changed.
set -euo pipefail

program="$1"
target="$2"
version="$3"

if ! go version -m "$program" | grep -q 'vcs.modified=false'; then
  echo "$program was not built from a clean commit" >&2
  exit 1
fi

# The release runs on Linux, so only this one can run.
if [[ "$target" == linux_amd64* ]]; then
  reported="$("$program" --version)"
  if [[ "$reported" != "vimeo-dl version $version" ]]; then
    echo "$program reports: $reported" >&2
    exit 1
  fi
fi
