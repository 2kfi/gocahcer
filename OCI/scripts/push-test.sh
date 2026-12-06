#!/usr/bin/env bash
# Push-path check against a running regproxy.
#
# Exercises the full upload protocol the way Docker does, then pulls the result
# back anonymously and verifies every blob against its digest.
set -uo pipefail

REG="${REG:-http://127.0.0.1:5999}"
USER="${REGPROXY_USER:-alice}"
PASS="${REGPROXY_PASS:-hunter2}"
ACCEPT='application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json'
PASSED=0
FAILED=0

ok()  { printf '  \033[32mPASS\033[0m %s\n' "$1"; PASSED=$((PASSED+1)); }
bad() { printf '  \033[31mFAIL\033[0m %s\n' "$1"; FAILED=$((FAILED+1)); }
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }

REPO="${REPO:-team/testapp}"

# digest_of echoes the sha256 of a file in digest form.
digest_of() { echo "sha256:$(sha256sum "$1" | cut -d' ' -f1)"; }

# upload_blob <file> — pushes one blob through the chunked upload protocol and
# echoes its digest.
upload_blob() {
  local file="$1" digest size loc
  digest=$(digest_of "$file")
  size=$(stat -c%s "$file")

  loc=$(curl -sS -u "$USER:$PASS" -X POST \
    -D - -o /dev/null "$REG/v2/$REPO/blobs/uploads/" \
    | tr -d '\r' | awk -F': ' 'tolower($1)=="location"{print $2}')

  if [ -z "$loc" ]; then
    echo "UPLOAD_START_FAILED" >&2
    return 1
  fi

  # Send the blob in chunks, which is what Docker does for real layers.
  split -b 262144 "$file" /tmp/opencode/chunk- || return 1
  for chunk in /tmp/opencode/chunk-*; do
    code=$(curl -sS -u "$USER:$PASS" -X PATCH \
      -H 'Content-Type: application/octet-stream' \
      -H "Content-Range: $size" \
      --data-binary "@$chunk" \
      -o /dev/null -w '%{http_code}' "$REG$loc")
    if [ "$code" != "202" ]; then
      echo "CHUNK_FAILED:$code" >&2
      return 1
    fi
  done
  rm -f /tmp/opencode/chunk-*

  curl -sS -u "$USER:$PASS" -X PUT \
    -o /dev/null -w '%{http_code}' "$REG$loc?digest=$digest"
  echo
  echo "$digest"
}

section "1. Write path requires authentication"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$REG/v2/$REPO/blobs/uploads/")
if [ "$code" = "401" ]; then
  ok "unauthenticated push refused with 401"
else
  bad "unauthenticated push returned $code, want 401"
fi

section "2. Wrong credentials are rejected"
code=$(curl -s -u "$USER:wrongpassword" -o /dev/null -w '%{http_code}' -X POST "$REG/v2/$REPO/blobs/uploads/")
if [ "$code" = "401" ]; then
  ok "wrong password refused with 401"
else
  bad "wrong password returned $code, want 401"
fi

section "3. Chunked blob upload"
mkdir -p /tmp/opencode/push
head -c 900000 /dev/urandom > /tmp/opencode/push/layer.tar.gz
printf '{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}' \
  > /tmp/opencode/push/config.json

layer_out=$(upload_blob /tmp/opencode/push/layer.tar.gz | tail -1)
if [[ "$layer_out" == sha256:* ]]; then
  ok "layer uploaded (${layer_out:0:23}...)"
else
  bad "layer upload failed: $layer_out"
fi

config_out=$(upload_blob /tmp/opencode/push/config.json | tail -1)
if [[ "$config_out" == sha256:* ]]; then
  ok "config uploaded (${config_out:0:23}...)"
else
  bad "config upload failed: $config_out"
fi

LAYER="$layer_out"
CONFIG="$config_out"
LAYER_SIZE=$(stat -c%s /tmp/opencode/push/layer.tar.gz)
CONFIG_SIZE=$(stat -c%s /tmp/opencode/push/config.json)

section "4. Digest verification on push"
# A blob whose bytes do not match its declared digest must be refused.
bogus="sha256:$(printf 'a%.0s' $(seq 1 64))"
loc=$(curl -sS -u "$USER:$PASS" -X POST -D - -o /dev/null "$REG/v2/$REPO/blobs/uploads/" \
  | tr -d '\r' | awk -F': ' 'tolower($1)=="location"{print $2}')
code=$(curl -sS -u "$USER:$PASS" -X PUT --data-binary 'not what you asked for' \
  -o /dev/null -w '%{http_code}' "$REG$loc?digest=$bogus")
if [ "$code" = "400" ]; then
  ok "mismatched upload digest refused with 400"
else
  bad "mismatched upload digest returned $code, want 400"
fi

section "5. Manifest push"
cat > /tmp/opencode/push/manifest.json <<EOF
{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"$CONFIG","size":$CONFIG_SIZE},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"$LAYER","size":$LAYER_SIZE}]}
EOF
MAN_DIGEST=$(digest_of /tmp/opencode/push/manifest.json)

code=$(curl -sS -u "$USER:$PASS" -X PUT \
  -H 'Content-Type: application/vnd.oci.image.manifest.v1+json' \
  --data-binary @/tmp/opencode/push/manifest.json \
  -o /dev/null -w '%{http_code}' "$REG/v2/$REPO/manifests/v1.0")
if [ "$code" = "201" ]; then
  ok "manifest pushed under tag v1.0"
else
  bad "manifest push returned $code, want 201"
fi

section "6. Manifest with a missing blob is refused"
cat > /tmp/opencode/push/bad.json <<EOF
{"schemaVersion":2,"config":{"digest":"$CONFIG","size":$CONFIG_SIZE},"layers":[{"digest":"sha256:$(printf 'b%.0s' $(seq 1 64))","size":10}]}
EOF
code=$(curl -sS -u "$USER:$PASS" -X PUT \
  -H 'Content-Type: application/vnd.oci.image.manifest.v1+json' \
  --data-binary @/tmp/opencode/push/bad.json \
  -o /dev/null -w '%{http_code}' "$REG/v2/$REPO/manifests/bad")
if [ "$code" = "400" ]; then
  ok "manifest referencing an absent blob refused with 400"
else
  bad "dangling manifest returned $code, want 400"
fi

section "7. Anonymous pull"
code=$(curl -s -o /tmp/opencode/push/pulled.json -w '%{http_code}' \
  -H "Accept: $ACCEPT" "$REG/v2/$REPO/manifests/v1.0")
if [ "$code" = "200" ]; then
  ok "pulled the pushed manifest without credentials"
else
  bad "anonymous pull returned $code, want 200"
fi

pulled=$(digest_of /tmp/opencode/push/pulled.json)
if [ "$pulled" = "$MAN_DIGEST" ]; then
  ok "pulled manifest matches what was pushed"
else
  bad "pulled manifest digest $pulled != pushed $MAN_DIGEST"
fi

curl -sS -o /tmp/opencode/push/pull-layer.bin "$REG/v2/$REPO/blobs/$LAYER"
if [ "$(digest_of /tmp/opencode/push/pull-layer.bin)" = "$LAYER" ]; then
  ok "pulled layer verifies against its digest"
else
  bad "pulled layer failed digest verification"
fi
if cmp -s /tmp/opencode/push/layer.tar.gz /tmp/opencode/push/pull-layer.bin; then
  ok "pulled layer is byte-identical to what was pushed"
else
  bad "pulled layer differs from the pushed one"
fi

section "8. Tag listing"
tags=$(curl -sS "$REG/v2/$REPO/tags/list")
echo "$tags" | grep -q 'v1.0' && ok "tag list shows the pushed tag" \
  || bad "tag list missing v1.0: $tags"
# The refused manifest must not appear.
echo "$tags" | grep -q 'bad' && bad "a rejected manifest left a tag behind" \
  || ok "rejected manifest left no tag"

section "9. Cross-repository mount"
code=$(curl -sS -u "$USER:$PASS" -X POST -o /dev/null -w '%{http_code}' \
  "$REG/v2/team/other/blobs/uploads/?mount=$LAYER&from=$REPO")
if [ "$code" = "201" ]; then
  ok "existing layer mounted into a second repository without re-uploading"
else
  bad "mount returned $code, want 201"
fi

section "10. Delete"
code=$(curl -sS -u "$USER:$PASS" -X DELETE -o /dev/null -w '%{http_code}' \
  "$REG/v2/$REPO/manifests/v1.0")
if [ "$code" = "202" ]; then
  ok "tag deleted"
else
  bad "delete returned $code, want 202"
fi
code=$(curl -s -o /dev/null -w '%{http_code}' -H "Accept: $ACCEPT" "$REG/v2/$REPO/manifests/v1.0")
if [ "$code" = "404" ]; then
  ok "deleted tag no longer resolves"
else
  bad "deleted tag still resolves with $code"
fi

printf '\n\033[1mRESULT: %d passed, %d failed\033[0m\n' "$PASSED" "$FAILED"
[ "$FAILED" -eq 0 ]