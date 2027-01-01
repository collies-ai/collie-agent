#!/bin/sh
# Tags and publishes collie-agent releases. Run by .github/workflows/release.yml, serialized by its concurrency
# group. Every run catches up on what earlier runs left undone, so a run that GitHub dropped from the queue, failed
# or was canceled is repaired by the next one:
#
# 1. On main (TAG_COMMITS=true): every first-parent commit since the last v* tag that has a releasable change gets its
#    own tag, oldest first, with the version scripts/next-version.sh picks. With no tag yet, only HEAD is tagged
#    (v0.1.0). The exception is a commit whose tag GitHub refuses because a later merge changed the workflow files
#    again: the next commit that gets a tag carries its changes (push_tag). Any other failed push ends the run.
# 2. Every v* tag (of the 20 highest) whose GitHub release is missing, a draft or lacks an asset is published with
#    GoReleaser, oldest first, replacing what a failed run left. Only the highest version is marked as the latest. Each
#    is built with the newest public suffix list (scripts/refresh-suffix-list.sh).
#
# Prints the tags it published, one per line, to $PUBLISHED_FILE (when set).
# Needs git, go, curl, gh (GH_TOKEN) and goreleaser (GITHUB_TOKEN). DRY_RUN=true prints the pushes and publications instead.
set -eu

here="$(cd "$(dirname "$0")" && pwd)"
dry="${DRY_RUN:-false}"
# poimo-agent's archives, and collie-agent's for the updaters of machines installed before the rename (.goreleaser.yaml).
assets="poimo-agent_darwin_amd64.tar.gz poimo-agent_darwin_arm64.tar.gz poimo-agent_linux_amd64.tar.gz poimo-agent_linux_arm64.tar.gz collie-agent_darwin_amd64.tar.gz collie-agent_darwin_arm64.tar.gz collie-agent_linux_amd64.tar.gz collie-agent_linux_arm64.tar.gz checksums.txt install.sh"

run() {
  if [ "$dry" = true ]; then
    echo "DRY_RUN: $*"
  else
    "$@"
  fi
}

# Pushes the tag of a commit. GitHub may refuse GITHUB_TOKEN a tag on a commit that main has left behind, when a later
# merge changed the workflow files again. Then the local tag is deleted, so that the next version counts this commit's
# changes too. Any other failure ends the run with the message on the log: a refusal in words we do not know, main's own
# tip refused (no later commit carries it), or a git command here that fails.
push_tag() { # tag commit
  if output="$(run git push origin "refs/tags/$1" 2>&1)"; then
    printf '%s\n' "$output"
    return 0
  fi
  printf '%s\n' "$output" >&2
  # shellcheck disable=SC2016 # the backticks are GitHub's
  printf '%s\n' "$output" |
    grep -q 'refusing to allow .* to create or update workflow .* without `workflows` permission' || return 1
  git fetch origin '+refs/heads/main:refs/remotes/origin/main' || return 1 # main may have moved since the first fetch
  main="$(git rev-parse --verify refs/remotes/origin/main)" || return 1
  [ "$2" != "$main" ] || return 1
  git merge-base --is-ancestor "$2" "$main" || return 1
  differ=0
  git diff --quiet "$2" "$main" -- .github/workflows || differ=$?
  [ "$differ" -eq 1 ] || return 1 # 0: the same files; more than 1: git could not compare them
  git tag -d "$1" || return 1
  echo "Skipping $1 on $2: GitHub refuses its tag because main's workflow files have changed since. The next commit tagged on main carries its changes."
}

git fetch --force --tags origin

if [ "${TAG_COMMITS:-false}" = true ]; then
  head="$(git rev-parse HEAD)"
  last="$(git tag --merged "$head" --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-v:refname | head -n1)"
  if [ -z "$last" ]; then
    commits="$head"
  else
    commits="$(git rev-list --first-parent --reverse "$last..$head")"
  fi
  for commit in $commits; do
    tag="$("$here/next-version.sh" "$commit")"
    [ -n "$tag" ] || continue
    echo "Tagging $commit as $tag"
    git tag -a "$tag" -m "poimo-agent $tag" "$commit"
    push_tag "$tag" "$commit"
  done
fi

release_complete() { # tag: the release exists, is published and has every asset
  names="$(gh release view "$1" --json isDraft,assets --jq 'select(.isDraft | not) | .assets[].name' 2>/dev/null)" || return 1
  for asset in $assets; do
    printf '%s\n' "$names" | grep -qxF "$asset" || return 1
  done
}

latest="$(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=-v:refname | head -n1)"
start="$(git rev-parse HEAD)"
for tag in $(git tag --list 'v[0-9]*.[0-9]*.[0-9]*' --sort=v:refname | tail -n 20); do
  if release_complete "$tag"; then
    continue
  fi
  echo "Publishing $tag"
  if [ "$tag" = "$latest" ]; then make_latest=true; else make_latest=false; fi
  rm -f internal/site/list/refreshed.dat # an older tag may not ignore it
  git checkout --quiet --detach "refs/tags/$tag"
  # The tag's own script: a tag from before it has none.
  [ ! -x scripts/refresh-suffix-list.sh ] || scripts/refresh-suffix-list.sh
  MAKE_LATEST="$make_latest" run goreleaser release --clean
  [ -z "${PUBLISHED_FILE:-}" ] || echo "$tag" >>"$PUBLISHED_FILE"
done
git checkout --quiet --detach "$start"
