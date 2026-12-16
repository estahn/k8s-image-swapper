#!/usr/bin/env bash
# Decides what the release workflow publishes. Writes tag, sha, create_tag and
# notes to $GITHUB_OUTPUT (or stdout when run locally). An empty tag means
# there is nothing to release.
#
# Inputs (environment):
#   EVENT          github.event_name: push, schedule or workflow_dispatch
#   REF_NAME       github.ref_name (the tag on a tag push)
#   INPUT_VERSION  workflow_dispatch input; empty means "next patch, if needed"
set -euo pipefail

out="${GITHUB_OUTPUT:-/dev/stdout}"
semver_re='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'

# Paths whose changes end up in the binary or the image.
release_paths=(go.mod go.sum Dockerfile main.go cmd pkg .goreleaser.yml ':(exclude)*_test.go')

emit() {
  {
    echo "tag=$1"
    echo "sha=${2:-}"
    echo "create_tag=${3:-false}"
    echo "notes=${4:-}"
    echo "prerelease=$([[ "${1:-}" == *-* ]] && echo true || echo false)"
  } >>"$out"
}

nothing() {
  echo "::notice::$1"
  emit ""
  exit 0
}

latest_stable() {
  git tag --merged HEAD --list 'v*' --sort=-v:refname |
    grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -n1
}

tag=""
create_tag=false

case "${EVENT}" in
  push)
    tag="${REF_NAME}"
    ;;
  workflow_dispatch | schedule)
    if [ -n "${INPUT_VERSION:-}" ]; then
      tag="${INPUT_VERSION}"
    else
      last="$(latest_stable)"
      [ -n "$last" ] || { echo "::error::No previous vX.Y.Z tag found"; exit 1; }

      if git diff --quiet "$last" HEAD -- "${release_paths[@]}"; then
        nothing "No code, dependency or image changes since $last. Nothing to release."
      fi

      # Features and breaking changes get a hand-written minor or major
      # release, not an automatic patch.
      if git log --format=%s "$last..HEAD" | grep -qE '^feat(\(.+\))?!?:|^[a-z]+(\(.+\))?!:'; then
        echo "::warning::Unreleased features or breaking changes since $last. Write docs/releases/vX.Y.0.md and release by hand."
        emit ""
        exit 0
      fi

      IFS=. read -r major minor patch <<<"${last#v}"
      tag="v${major}.${minor}.$((patch + 1))"
    fi
    ;;
  *)
    echo "::error::Unsupported event ${EVENT}"
    exit 1
    ;;
esac

if ! [[ "$tag" =~ $semver_re ]]; then
  echo "::error::${tag} is not a vX.Y.Z version"
  exit 1
fi

if git rev-parse -q --verify "refs/tags/${tag}" >/dev/null; then
  sha="$(git rev-parse "${tag}^{commit}")"
else
  [ "${EVENT}" != push ] || { echo "::error::Tag ${tag} not found"; exit 1; }
  sha="$(git rev-parse HEAD)"
  create_tag=true
fi

notes_file="docs/releases/${tag}.md"
# A pre-release (v2.0.0-alpha.1) without its own notes uses the notes of the
# release it leads up to (v2.0.0); the workflow marks them as a pre-release.
final_notes="docs/releases/${tag%%-*}.md"
if git cat-file -e "${sha}:${notes_file}" 2>/dev/null; then
  notes="${notes_file}"
elif [[ "$tag" == *-* ]] && git cat-file -e "${sha}:${final_notes}" 2>/dev/null; then
  notes="${final_notes}"
elif [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.0$ ]]; then
  echo "::error::${tag} is a minor or major release and needs curated notes in ${notes_file}"
  exit 1
else
  # Patch releases fall back to GoReleaser's changelog.
  notes=""
fi

echo "::notice::Releasing ${tag} at ${sha}${notes:+ with notes from ${notes}}"
emit "$tag" "$sha" "$create_tag" "$notes"
