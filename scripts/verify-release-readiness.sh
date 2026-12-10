#!/bin/sh
# Release readiness gate. Publication may proceed only after this script accepts a
# READY decision that is signed by the pinned qualification identity and names the
# exact revision, version, release manifest and artifact digests.
#
#   verify-release-readiness.sh --decision FILE --revision SHA --version VERSION \
#       --artifacts DIR (--trust ALLOWED_SIGNERS | --test-trust ALLOWED_SIGNERS) \
#       [--signature FILE] [--tag TAG] [--sentinel FILE] [--verify-only]
#   verify-release-readiness.sh --self-test
#
# The decision is signed with `ssh-keygen -Y sign` (namespace below). The trust file is an
# OpenSSH allowed_signers file supplied from outside the candidate (for the tag workflow,
# the WE_RELEASE_ALLOWED_SIGNERS repository variable); it may not live in the source tree
# or the artifact directory. --test-trust selects a separate test identity and namespace,
# so a test signature can never satisfy the production check. Without --verify-only an
# accepted decision reaches the publication sentinel, which publishes nothing.
set -eu

HERE=$(cd "$(dirname "$0")" && pwd -P)
ROOT=$(cd "$HERE/.." && pwd -P)
TOOL="$HERE/release_tool.py"
PROD_IDENTITY="release-qualification@wrongendpoint"
PROD_NAMESPACE="wrongendpoint-release-readiness@v1"
TEST_IDENTITY="release-qualification-TEST@wrongendpoint.invalid"
TEST_NAMESPACE="wrongendpoint-release-readiness-TEST"
PY=""
for candidate in python3 python; do
  if "$candidate" -c 'import sys; sys.exit(sys.version_info < (3, 9))' >/dev/null 2>&1; then PY=$candidate; break; fi
done

deny() {
  echo "release-gate: DENY: $*" >&2
  exit 1
}

usage() {
  sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

# One path format for every side of a comparison: resolved, case-normalised on Windows and
# with forward slashes, so Git Bash and native Windows paths compare correctly.
realpath_of() {
  "$PY" -I -c 'import os, sys; print(os.path.normcase(os.path.realpath(sys.argv[1])).replace(os.sep, "/"))' "$1"
}

inside() {
  case "$1/" in "$2"/*) return 0 ;; esac
  return 1
}

verify_main() {
  decision="" signature="" revision="" version="" artifacts="" trust="" trust_kind="" tag="" sentinel="" verify_only=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --decision) decision=${2:?}; shift 2 ;;
      --signature) signature=${2:?}; shift 2 ;;
      --revision) revision=${2:?}; shift 2 ;;
      --version) version=${2:?}; shift 2 ;;
      --artifacts) artifacts=${2:?}; shift 2 ;;
      --trust) [ -z "$trust" ] || usage; trust=${2:?}; trust_kind="production"; shift 2 ;;
      --test-trust) [ -z "$trust" ] || usage; trust=${2:?}; trust_kind="test"; shift 2 ;;
      --tag) tag=${2:?}; shift 2 ;;
      --sentinel) sentinel=${2:?}; shift 2 ;;
      --verify-only) verify_only=1; shift ;;
      *) usage ;;
    esac
  done
  [ -n "$decision" ] && [ -n "$revision" ] && [ -n "$version" ] && [ -n "$artifacts" ] || usage
  [ -n "$trust" ] || deny "no trust root: pass --trust with the externally supplied allowed_signers file"
  [ -n "$signature" ] || signature="$decision.sig"
  command -v ssh-keygen >/dev/null 2>&1 || deny "ssh-keygen is required to check the decision signature"
  [ -n "$PY" ] || deny "python3 is required"

  [ -f "$decision" ] || deny "readiness decision $decision is missing"
  [ -f "$signature" ] || deny "readiness decision signature $signature is missing"
  [ -f "$trust" ] || deny "trust root $trust is missing"
  [ -d "$artifacts" ] || deny "artifact directory $artifacts is missing"

  if [ "$trust_kind" = production ]; then
    identity=$PROD_IDENTITY namespace=$PROD_NAMESPACE
    trust_real=$(realpath_of "$trust")
    artifacts_real=$(realpath_of "$artifacts")
    root_real=$(realpath_of "$ROOT")
    if inside "$trust_real" "$root_real" || inside "$trust_real" "$artifacts_real"; then
      deny "trust root $trust is candidate-authored (inside the source tree or artifact directory)"
    fi
  else
    identity=$TEST_IDENTITY namespace=$TEST_NAMESPACE
  fi

  if [ -n "$tag" ]; then
    peeled=$(git -C "$ROOT" rev-parse --verify --quiet "refs/tags/$tag^{commit}") || deny "tag $tag does not exist"
    [ "$peeled" = "$revision" ] || deny "tag $tag peels to $peeled, not $revision"
  fi

  if ! ssh-keygen -Y verify -f "$trust" -I "$identity" -n "$namespace" -s "$signature" <"$decision" >/dev/null 2>&1; then
    deny "decision signature is not from the trusted $trust_kind identity $identity"
  fi

  summary=$("$PY" -I "$TOOL" verify --decision "$decision" --revision "$revision" --version "$version" --artifacts "$artifacts") || exit 1
  echo "release-gate: READY verified for $version at $revision (trust=$trust_kind): $summary"
  if [ "$verify_only" = 1 ]; then
    return 0
  fi
  echo "release-gate: PUBLICATION SENTINEL (no-op): $version $revision trust=$trust_kind; nothing was tagged, uploaded, pushed or deployed"
  if [ -n "$sentinel" ]; then
    printf '{"sentinel":"no-op","trust":"%s","version":"%s","revision":"%s","summary":%s}\n' \
      "$trust_kind" "$version" "$revision" "$summary" >"$sentinel"
  fi
}

# ---- offline self-test with labelled test trust

self_test() {
  command -v ssh-keygen >/dev/null 2>&1 || { echo "self-test: ssh-keygen is required" >&2; exit 1; }
  [ -n "$PY" ] || { echo "self-test: python3 is required" >&2; exit 1; }
  work=$(mktemp -d "${TMPDIR:-/tmp}/we-release-selftest.XXXXXX")
  trap 'rm -rf "$work"' EXIT INT TERM
  version="v9.8.7-selftest"
  revision="0123456789abcdef0123456789abcdef01234567"
  other_revision="fedcba9876543210fedcba9876543210fedcba98"
  failures=0 passed=0

  ssh-keygen -q -t ed25519 -N '' -C "$TEST_IDENTITY" -f "$work/qualifier" >/dev/null
  ssh-keygen -q -t ed25519 -N '' -C "untrusted" -f "$work/untrusted" >/dev/null
  echo "$TEST_IDENTITY namespaces=\"$TEST_NAMESPACE\" $(cat "$work/qualifier.pub")" >"$work/test_signers"
  echo "$PROD_IDENTITY namespaces=\"$PROD_NAMESPACE\" $(cat "$work/qualifier.pub")" >"$work/prod_signers"
  echo "$TEST_IDENTITY namespaces=\"$TEST_NAMESPACE\" valid-before=\"20000101\" $(cat "$work/qualifier.pub")" >"$work/expired_signers"

  "$PY" -I "$TOOL" fixture --out "$work/golden" --version "$version" --revision "$revision"

  sign() { # key namespace file
    rm -f "$3.sig"
    ssh-keygen -q -Y sign -f "$1" -n "$2" "$3" >/dev/null 2>&1
  }
  fresh() { # case-name: copy golden artifacts and write a signed READY decision
    dir="$work/case-$1"
    cp -R "$work/golden" "$dir"
    "$PY" -I "$TOOL" decision --artifacts "$dir" --status READY --label "self-test (TEST TRUST)" --out "$dir.decision"
    sign "$work/qualifier" "$TEST_NAMESPACE" "$dir.decision"
  }
  run_case() { # expect name reason args...
    expect=$1 name=$2 reason=$3
    shift 3
    if out=$(sh "$HERE/verify-release-readiness.sh" "$@" 2>&1); then rc=0; else rc=$?; fi
    sentinel_seen=0
    case "$out" in *"PUBLICATION SENTINEL"*) sentinel_seen=1 ;; esac
    ok=0
    case "$expect" in
      deny) [ "$rc" -ne 0 ] && [ "$sentinel_seen" = 0 ] && printf '%s' "$out" | grep -qF -- "$reason" && ok=1 ;;
      verify) [ "$rc" -eq 0 ] && [ "$sentinel_seen" = 0 ] && ok=1 ;;
      publish) [ "$rc" -eq 0 ] && [ "$sentinel_seen" = 1 ] && ok=1 ;;
    esac
    if [ "$ok" = 1 ]; then
      passed=$((passed + 1))
      echo "ok   $expect  $name${reason:+ ($reason)}"
    else
      failures=$((failures + 1))
      echo "FAIL $expect  $name (exit $rc)"
      echo "$out" | sed 's/^/     /'
    fi
  }
  args() { # dir [decision]
    echo "--decision ${2:-$1.decision} --revision $revision --version $version --artifacts $1 --test-trust $work/test_signers"
  }
  replace_member() { # archive-path: rewrite one byte inside the archive file
    "$PY" -I -c 'import sys
p = sys.argv[1]
b = bytearray(open(p, "rb").read())
b[len(b) // 2] ^= 0xFF
open(p, "wb").write(bytes(b))' "$1"
  }

  fresh ready
  d="$work/case-ready"
  # shellcheck disable=SC2046
  run_case publish "exact READY reaches the no-op publication sentinel" "" $(args "$d") --sentinel "$work/sentinel.json"
  # shellcheck disable=SC2046
  run_case verify "exact READY with --verify-only stops before the sentinel" "" $(args "$d") --verify-only
  if [ -f "$work/sentinel.json" ] && grep -q '"sentinel":"no-op"' "$work/sentinel.json" && grep -q '"trust":"test"' "$work/sentinel.json"; then
    passed=$((passed + 1)); echo "ok   file    sentinel records a no-op test-trust publication"
  else
    failures=$((failures + 1)); echo "FAIL file    sentinel file missing or mislabelled"
  fi

  # shellcheck disable=SC2046
  run_case deny "missing decision" "is missing" $(args "$d" "$work/absent.json")
  rm -f "$work/nosig.json"; cp "$d.decision" "$work/nosig.json"
  # shellcheck disable=SC2046
  run_case deny "decision without a signature" "signature" $(args "$d" "$work/nosig.json")
  run_case deny "no trust root" "no trust root" --decision "$d.decision" --revision "$revision" --version "$version" --artifacts "$d"

  "$PY" -I "$TOOL" decision --artifacts "$d" --status BLOCKED --label "self-test (TEST TRUST)" --out "$work/blocked.json"
  sign "$work/qualifier" "$TEST_NAMESPACE" "$work/blocked.json"
  # shellcheck disable=SC2046
  run_case deny "signed BLOCKED decision" "not READY" $(args "$d" "$work/blocked.json")

  run_case deny "stale revision" "is for revision" --decision "$d.decision" --revision "$other_revision" --version "$version" \
    --artifacts "$d" --test-trust "$work/test_signers"
  "$PY" -I "$TOOL" decision --artifacts "$d" --status READY --label "self-test (TEST TRUST)" --revision "$other_revision" --out "$work/stale.json"
  sign "$work/qualifier" "$TEST_NAMESPACE" "$work/stale.json"
  # shellcheck disable=SC2046
  run_case deny "decision signed for a stale revision" "is for revision" $(args "$d" "$work/stale.json")
  run_case deny "version mismatch" "is for version" --decision "$d.decision" --revision "$revision" --version "v9.8.8" \
    --artifacts "$d" --test-trust "$work/test_signers"
  "$PY" -I "$TOOL" decision --artifacts "$d" --status READY --label "self-test (TEST TRUST)" --version "v9.8.6" --out "$work/oldver.json"
  sign "$work/qualifier" "$TEST_NAMESPACE" "$work/oldver.json"
  # shellcheck disable=SC2046
  run_case deny "decision signed for another version" "is for version" $(args "$d" "$work/oldver.json")

  cp "$d.decision" "$work/untrusted.json"
  sign "$work/untrusted" "$TEST_NAMESPACE" "$work/untrusted.json"
  # shellcheck disable=SC2046
  run_case deny "signature from an untrusted key" "not from the trusted test identity" $(args "$d" "$work/untrusted.json")
  cp "$d.decision" "$work/tampered.json"; cp "$d.decision.sig" "$work/tampered.json.sig"
  "$PY" -I -c 'import sys
p = sys.argv[1]
open(p, "a").write(" ")' "$work/tampered.json"
  # shellcheck disable=SC2046
  run_case deny "decision edited after signing (bad signature)" "not from the trusted test identity" $(args "$d" "$work/tampered.json")
  cp "$d.decision" "$work/wrongns.json"
  sign "$work/qualifier" "$PROD_NAMESPACE" "$work/wrongns.json"
  # shellcheck disable=SC2046
  run_case deny "test key signing in the production namespace under test trust" "not from the trusted test identity" $(args "$d" "$work/wrongns.json")
  run_case deny "test-signed decision checked against production identity" "not from the trusted production identity" --decision "$d.decision" --revision "$revision" \
    --version "$version" --artifacts "$d" --trust "$work/prod_signers"
  run_case deny "expired trusted key" "not from the trusted test identity" --decision "$d.decision" --revision "$revision" --version "$version" \
    --artifacts "$d" --test-trust "$work/expired_signers"
  cp "$d.decision" "$work/prod.json"
  sign "$work/qualifier" "$PROD_NAMESPACE" "$work/prod.json"
  run_case verify "production identity path with an external stand-in trust root" "" --decision "$work/prod.json" \
    --revision "$revision" --version "$version" --artifacts "$d" --trust "$work/prod_signers" --verify-only
  run_case deny "production trust root inside the source tree" "candidate-authored" --decision "$work/prod.json" --revision "$revision" \
    --version "$version" --artifacts "$d" --trust "$ROOT/LICENSE"
  fresh trustinside; cp "$work/prod_signers" "$work/case-trustinside/allowed_signers"
  run_case deny "production trust root inside the artifact directory" "candidate-authored" --decision "$work/prod.json" --revision "$revision" \
    --version "$version" --artifacts "$work/case-trustinside" --trust "$work/case-trustinside/allowed_signers"

  fresh archive; replace_member "$work/case-archive/wrongendpoint_${version}_linux_amd64.tar.gz"
  # shellcheck disable=SC2046
  run_case deny "altered linux/amd64 archive" "_linux_amd64.tar.gz was altered" $(args "$work/case-archive")
  fresh winzip; replace_member "$work/case-winzip/wrongendpoint_${version}_windows_amd64.zip"
  # shellcheck disable=SC2046
  run_case deny "altered windows/amd64 archive" "_windows_amd64.zip was altered" $(args "$work/case-winzip")
  fresh missing; rm "$work/case-missing/wrongendpoint_${version}_darwin_arm64.tar.gz"
  # shellcheck disable=SC2046
  run_case deny "missing darwin/arm64 archive" "_darwin_arm64.tar.gz is missing" $(args "$work/case-missing")
  fresh sdk; replace_member "$work/case-sdk/wrongendpoint-sdk-${version#v}.tgz"
  # shellcheck disable=SC2046
  run_case deny "altered SDK package" ".tgz was altered" $(args "$work/case-sdk")
  fresh sdkmissing; rm "$work/case-sdkmissing/wrongendpoint-sdk-${version#v}.tgz"
  # shellcheck disable=SC2046
  run_case deny "missing SDK package" ".tgz is missing" $(args "$work/case-sdkmissing")
  fresh provider; replace_member "$work/case-provider/terraform-provider-wrongendpoint_${version#v}_linux_arm64.zip"
  # shellcheck disable=SC2046
  run_case deny "altered provider package" "_linux_arm64.zip was altered" $(args "$work/case-provider")
  fresh providermissing; rm "$work/case-providermissing/terraform-provider-wrongendpoint_${version#v}_windows_amd64.zip"
  # shellcheck disable=SC2046
  run_case deny "missing provider package" "_windows_amd64.zip is missing" $(args "$work/case-providermissing")
  fresh oci; replace_member "$work/case-oci/wrongendpoint_${version}_oci.tar"
  # shellcheck disable=SC2046
  run_case deny "altered OCI layout" "_oci.tar was altered" $(args "$work/case-oci")
  fresh ocimissing; rm "$work/case-ocimissing/wrongendpoint_${version}_oci.tar"
  # shellcheck disable=SC2046
  run_case deny "missing OCI layout" "_oci.tar is missing" $(args "$work/case-ocimissing")
  fresh extra; echo extra >"$work/case-extra/wrongendpoint_v9.8.6_linux_amd64.tar.gz"
  # shellcheck disable=SC2046
  run_case deny "unlisted version-mismatched object" "unlisted files" $(args "$work/case-extra")
  fresh manifest; printf ' ' >>"$work/case-manifest/release-manifest.json"
  # shellcheck disable=SC2046
  run_case deny "altered release manifest" "differs from the qualified manifest" $(args "$work/case-manifest")
  fresh sums; printf '' >"$work/case-sums/SHA256SUMS"
  # shellcheck disable=SC2046
  run_case deny "altered SHA256SUMS" "SHA256SUMS differs" $(args "$work/case-sums")

  # A consistent but different release: regenerate every digest, then present it under the
  # decision for the golden release. Rebuilt objects must match the qualified digests.
  "$PY" -I "$TOOL" fixture --out "$work/case-rebuilt" --version "$version" --revision "$revision" --epoch 1700000001
  # shellcheck disable=SC2046
  run_case deny "rebuild whose digests differ from the qualified digests" "differs from the qualified manifest" $(args "$work/case-rebuilt" "$d.decision")

  # Releases whose digests a qualifier signed but whose contents break the release rules.
  for defect in image-binary:"linux/arm64 binaries differ from the linux/arm64 archive" \
    missing-notices:"missing wrongendpoint_${version}_darwin_amd64/THIRD_PARTY_NOTICES.md" \
    sdk-version:"SDK package: version" dirty-source:"modified source tree"; do
    "$PY" -I "$TOOL" fixture --out "$work/defect-${defect%%:*}" --version "$version" --revision "$revision" --defect "${defect%%:*}"
    "$PY" -I "$TOOL" decision --artifacts "$work/defect-${defect%%:*}" --status READY --label "self-test (TEST TRUST)" \
      --out "$work/defect-${defect%%:*}.decision"
    sign "$work/qualifier" "$TEST_NAMESPACE" "$work/defect-${defect%%:*}.decision"
    # shellcheck disable=SC2046
    run_case deny "signed release with defect ${defect%%:*}" "${defect#*:}" $(args "$work/defect-${defect%%:*}")
  done

  echo "self-test: $passed passed, $failures failed"
  [ "$failures" -eq 0 ]
}

case "${1:-}" in
  --self-test) [ $# -eq 1 ] || usage; self_test ;;
  "" | -h | --help) usage ;;
  *) verify_main "$@" ;;
esac
