#!/usr/bin/env bash

set -euo pipefail

release_die() {
  echo "release error: $*" >&2
  exit 1
}

release_require_command() {
  command -v "$1" >/dev/null 2>&1 || release_die "required command not found: $1"
}

release_sha256_file() {
  local path="$1"

  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "${path}" | awk '{print $1}'
  else
    shasum -a 256 "${path}" | awk '{print $1}'
  fi
}

release_validate_digest() {
  [[ "$1" =~ ^sha256:[a-f0-9]{64}$ ]] || release_die "invalid sha256 digest: $1"
}

release_validate_commit() {
  [[ "$1" =~ ^[a-f0-9]{40}$ ]] || release_die "expected a full 40-character commit SHA: $1"
}

release_manifest_digest() {
  local reference="$1"
  local raw_file
  raw_file="$(mktemp)"

  if ! docker buildx imagetools inspect "${reference}" --raw >"${raw_file}"; then
    rm -f "${raw_file}"
    return 1
  fi
  printf 'sha256:%s\n' "$(release_sha256_file "${raw_file}")"
  rm -f "${raw_file}"
}

release_has_transient_or_auth_error() {
  grep -Eqi \
    '(http|status( code)?|error:?)[[:space:]]*(401|403|429|500|502|503|504)([^[:alnum:]_]|$)|unauthorized|authentication required|access to the resource is denied|denied:|forbidden|credential|executable file not found|command not found|no such host|connection refused|timeout|timed out|unexpected eof' \
    "$1"
}

release_is_gh_not_found_error() {
  local error_file="$1"
  ! release_has_transient_or_auth_error "${error_file}" &&
    grep -Eq '^gh: Not Found \(HTTP 404\)$|^HTTP 404: Not Found$' "${error_file}"
}

release_is_image_not_found_error() {
  local error_file="$1"
  ! release_has_transient_or_auth_error "${error_file}" &&
    grep -Eqi 'manifest unknown|name unknown|not found: not found$|^error:[[:space:]].*:[[:space:]]*not found$' "${error_file}"
}

release_is_helm_oci_not_found_error() {
  local error_file="$1"
  local expected_ref="${2:-}"
  [[ -n "${expected_ref}" ]] || release_die "expected OCI chart reference is required"
  ! release_has_transient_or_auth_error "${error_file}" &&
    grep -Fxq "Error: failed to perform \"FetchReference\" on source: ${expected_ref}: not found" "${error_file}"
}
