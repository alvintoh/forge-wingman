#!/usr/bin/env bash
# Plans and applies one deployable's new image, refusing a plan that changes
# anything else. Run from the repo root:
#   apply-image.sh <surface|dispatcher> <tofu plan -var arguments>
# Both deploys write one state, so the other's apply can make this plan stale. Only
# that error is retried, from a new plan that is checked again.
# Writes superseded=true to GITHUB_OUTPUT when a newer commit on main owns the deploy.
set -euo pipefail

# refuse_unknown fails a value under template that is unknown until apply, which in
# the job may be an env var, a secret reference or an account. The computed fields
# (generation, etag, conditions) sit at the top level.
case "$1" in
surface)
  target=google_cloud_run_v2_service.surface
  image_path='["template", 0, "containers", 0, "image"]'
  refuse_unknown=false
  sources=(cmd/surface web internal Dockerfile go.mod go.sum)
  ;;
dispatcher)
  target=google_cloud_run_v2_job.dispatcher
  image_path='["template", 0, "template", 0, "containers", 0, "image"]'
  refuse_unknown=true
  sources=(cmd/dispatcher internal Dockerfile go.mod go.sum)
  ;;
*)
  echo "unknown deployable '$1'" >&2
  exit 1
  ;;
esac
deployable=$1
shift

attempts=3
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

tofu -chdir=infra init -input=false -lockfile=readonly

for ((attempt = 1; attempt <= attempts; attempt++)); do
  # An older commit never overwrites a newer image: when main has moved on and the
  # newer commits change this deployable too, their own run deploys them.
  git fetch --no-tags --depth=1 origin main
  head=$(git rev-parse FETCH_HEAD)
  changed=$(git diff --name-only "$GITHUB_SHA" "$head" -- "${sources[@]}")
  if [ -n "$changed" ]; then
    echo "main is at $head, which changes the $deployable again; its run deploys it" | tee -a "$GITHUB_STEP_SUMMARY"
    echo "superseded=true" >>"$GITHUB_OUTPUT"
    exit 0
  fi

  tofu -chdir=infra plan -input=false -lock-timeout=5m -target="$target" -out="$tmp/plan" "$@"
  tofu -chdir=infra show -json "$tmp/plan" >"$tmp/plan.json"

  # No change at all is a re-run of a digest already applied.
  if jq -e '[.resource_changes[] | select(.change.actions != ["no-op"])] | length == 0' "$tmp/plan.json" >/dev/null; then
    echo "the $deployable already has this image; nothing to apply"
    exit 0
  fi

  # One resource, updated in place, and only its container image; an attribute
  # unknown until apply is not a change.
  jq -e --arg target "$target" --argjson image "$image_path" --argjson refuse_unknown "$refuse_unknown" '
    def unknown($u; $p): any(range(0; ($p | length) + 1) as $i | (try ($u | getpath($p[0:$i])) catch null); . == true);
    [.resource_changes[] | select(.change.actions != ["no-op"])] as $changes
    | ($changes | length) == 1
    and $changes[0].address == $target
    and $changes[0].change.actions == ["update"]
    and ($changes[0].change as $c
      | (($refuse_unknown | not)
          or ([$c.after_unknown | paths(. == true) | select(.[0] == "template")] | length) == 0)
      and ([($c.before, $c.after) | paths(type != "object" and type != "array")] | unique
        | map(select(
            (. as $p | ($c.before | try getpath($p) catch null)) != (. as $p | ($c.after | try getpath($p) catch null))
            and (unknown($c.after_unknown; .) | not)))
        | . == [$image]))
  ' "$tmp/plan.json" || {
    echo "the plan changes more than the $deployable's image:"
    jq '[.resource_changes[] | select(.change.actions != ["no-op"]) | {address, actions: .change.actions}]' "$tmp/plan.json"
    exit 1
  }

  # Without colour, so that the error's own line can be matched exactly.
  if tofu -chdir=infra apply -input=false -no-color -lock-timeout=5m "$tmp/plan" 2>"$tmp/errors"; then
    cat "$tmp/errors" >&2
    exit 0
  fi
  cat "$tmp/errors" >&2
  if [ "$(grep '^Error: ' "$tmp/errors")" != "Error: Saved plan is stale" ]; then
    echo "::error::the $deployable was not deployed: the apply failed, see its error above"
    exit 1
  fi
  echo "plan $attempt of $attempts went stale: another apply changed the state first"
done

echo "::error::the $deployable was not deployed: its plan went stale $attempts times because other applies kept changing the state; run the workflow again"
exit 1
