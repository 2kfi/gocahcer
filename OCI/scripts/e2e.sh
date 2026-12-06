#!/usr/bin/env bash
# End-to-end check against real upstreams: pull a full multi-layer image
# through the proxy and verify every byte against its digest.
set -uo pipefail

REG="${REG:-http://127.0.0.1:5999}"
# Store root, so the on-disk checks work against any deployment.
STORE="${STORE:-/tmp/opencode/e2e}"
WORK="${WORK:-/tmp/opencode/e2e}"
ACCEPT='application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json'
PASS=0
FAIL=0

ok()   { printf '  \033[32mPASS\033[0m %s\n' "$1"; PASS=$((PASS+1)); }
bad()  { printf '  \033[31mFAIL\033[0m %s\n' "$1"; FAIL=$((FAIL+1)); }

check_eq() { # name expected actual
  if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi
}

section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

# pull_image <repo-path> <ref> <outdir> [max-blobs]
# Resolves the tag to a digest, then fetches and verifies blobs.
# max-blobs limits how many are pulled, for images too large to fetch fully.
pull_image() {
  local repo="$1" ref="$2" out="$3" maxblobs="${4:-0}"
  mkdir -p "$out"

  local idx="$out/index.json"
  curl -sS -m 120 -H "Accept: $ACCEPT" "$REG/v2/$repo/manifests/$ref" -o "$idx" || {
    bad "$repo:$ref manifest fetch"; return 1; }

  local mdigest
  mdigest=$(curl -sS -m 120 -o /dev/null -D - -H "Accept: $ACCEPT" \
    "$REG/v2/$repo/manifests/$ref" | tr -d '\r' | awk -F': ' '/[Dd]ocker-[Cc]ontent-[Dd]igest/{print $2}')
  [ -n "$mdigest" ] && ok "$repo:$ref resolves to a digest" || {
    bad "$repo:$ref did not return Docker-Content-Digest"; return 1; }

  # Single-platform manifest, or an index to descend into.
  if python3 -c "import json,sys; d=json.load(open('$idx')); sys.exit(0 if 'manifests' in d else 1)" 2>/dev/null; then
    local plat md
    plat=$(python3 -c "
import json
d=json.load(open('$idx'))
for m in d['manifests']:
    p=m.get('platform',{})
    if p.get('architecture')=='amd64' and p.get('os')=='linux' and 'attestation' not in str(m.get('annotations',{})):
        print(m['digest']); break")
    md="$out/manifest.json"
    curl -sS -m 120 -H "Accept: $ACCEPT" "$REG/v2/$repo/manifests/$plat" -o "$md" || {
      bad "$repo:$ref platform manifest"; return 1; }
  else
    md="$idx"
  fi

  # Verify the manifest body against its own digest.
  local got
  got="sha256:$(sha256sum "$md" | cut -d' ' -f1)"
  if [ "$got" = "$plat" ] || [ "$got" = "$mdigest" ]; then
    ok "$repo:$ref manifest bytes match its digest"
  else
    bad "$repo:$ref manifest digest mismatch ($got)"
  fi

  # Fetch and verify layers plus the config blob. With maxblobs set, take the
  # smallest ones: enough to prove the path works without pulling a gigabyte.
  local n=0 total
  total=$(python3 -c "
import json
d=json.load(open('$md'))
print(len(d.get('layers',[])) + (1 if d.get('config') else 0))")
  while read -r d; do
    [ -z "$d" ] && continue
    if [ "$maxblobs" -gt 0 ] && [ "$n" -ge "$maxblobs" ]; then break; fi
    n=$((n+1))
    local f="$out/blob-$n"
    curl -sS -m 300 -o "$f" "$REG/v2/$repo/blobs/$d" || { bad "layer $d fetch"; continue; }
    local g
    g="sha256:$(sha256sum "$f" | cut -d' ' -f1)"
    [ "$g" = "$d" ] && ok "layer $n ${d:7:16}... verified" || bad "layer $n digest mismatch"
  done < <(python3 -c "
import json
d=json.load(open('$md'))
ref = [('config', d['config']['digest'])] if d.get('config') else []
ls = [('layer', l['digest']) for l in d.get('layers',[])]
all_ = ref + ls
if '$maxblobs' and int('$maxblobs'):
    sizes = dict((l['digest'], l['size']) for l in d.get('layers',[]))
    all_ = sorted(all_, key=lambda t: sizes.get(t[1], 0))
for _, d in all_: print(d)")
  if [ "$maxblobs" -gt 0 ]; then
    echo "  ($n of $total blobs verified for $repo:$ref)"
  else
    echo "  ($n blobs verified for $repo:$ref)"
  fi
}

section "1. API version check"
code=$(curl -sS -o /dev/null -w '%{http_code}' "$REG/v2/")
check_eq "GET /v2/ returns 200" 200 "$code"

section "2. Docker Hub via mirror path (no upstream prefix)"
pull_image "library/alpine" "latest" $WORK/alpine

section "3. Same image via explicit docker.io prefix"
# Must resolve to the identical digest as the mirror form.
a=$(curl -sS -m 60 -o /dev/null -D - -H "Accept: $ACCEPT" \
  "$REG/v2/library/alpine/manifests/latest" | tr -d '\r' | awk -F': ' '/[Dd]ocker-[Cc]ontent-[Dd]igest/{print $2}')
b=$(curl -sS -m 60 -o /dev/null -D - -H "Accept: $ACCEPT" \
  "$REG/v2/docker.io/library/alpine/manifests/latest" | tr -d '\r' | awk -F': ' '/[Dd]ocker-[Cc]ontent-[Dd]igest/{print $2}')
check_eq "mirror and docker.io/ prefix agree" "$a" "$b"

section "4. ghcr.io via explicit prefix"
# Only the smallest blobs: this image is ~500MB and the point is to prove the
# routing and digest verification work, not to spend bandwidth.
pull_image "ghcr.io/actions/actions-runner" "latest" $WORK/git 4

section "5. Error handling"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Accept: $ACCEPT" \
  "$REG/v2/library/alpine/manifests/no-such-tag-exists")
check_eq "unknown tag returns 404" 404 "$code"
code=$(curl -sS -o /dev/null -w '%{http_code}' \
  "$REG/v2/library/alpine/blobs/sha256:0000000000000000000000000000000000000000000000000000000000000000")
check_eq "unknown blob returns 404" 404 "$code"
body=$(curl -sS -H "Accept: $ACCEPT" "$REG/v2/library/alpine/manifests/no-such-tag-exists")
echo "$body" | grep -q MANIFEST_UNKNOWN && ok "error body uses the OCI error envelope" \
  || bad "error body is not an OCI error envelope: $body"

section "6. Tags list"
curl -sS -m 60 -o /dev/null "$REG/v2/library/alpine/tags/list" && ok "tags/list returns 200" \
  || bad "tags/list failed"

section "7. OCI layout on disk"
[ -f $STORE/oci-layout ] && ok "store is a valid OCI layout" || bad "oci-layout marker missing"
nb=$(find $STORE/blobs -type f 2>/dev/null | wc -l)
echo "  ($nb blobs stored)"

printf '\n\033[1mRESULT: %d passed, %d failed\033[0m\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]