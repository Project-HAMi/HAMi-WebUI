#!/usr/bin/env bash

set -euo pipefail

action=${1:-}
if [[ -z "${action}" ]]; then
  echo "usage: $0 <start|wait|delete>" >&2
  exit 2
fi

kind_version="v0.27.0"
kind_sha256="a6875aaea358acf0ac07786b1a6755d08fd640f4c79b7a2e46681cc13f49a04b"
kind_node_image="kindest/node:v1.30.10@sha256:4de75d0e82481ea846c0ed1de86328d821c1e6a6a91ac37bf804e5313670e507"
cluster_name="hami-webui-unified-smoke"

runner_temp=${RUNNER_TEMP:-/tmp}
state_dir="${runner_temp}/hami-webui-kind-smoke"
kind_bin="${runner_temp}/bin/kind"
kubeconfig_path="${runner_temp}/${cluster_name}.kubeconfig"
log_file="${state_dir}/start.log"
pid_file="${state_dir}/pid"
rc_file="${state_dir}/rc"
printed_file="${state_dir}/printed"
script_path=$0

print_log_once() {
  if [[ -f "${log_file}" && ! -f "${printed_file}" ]]; then
    touch "${printed_file}"
    echo "::group::Start pinned Kubernetes API"
    cat "${log_file}"
    echo "::endgroup::"
  fi
}

pgroup_alive() {
  local pgid=$1
  kill -0 -- "-${pgid}" 2>/dev/null || kill -0 "${pgid}" 2>/dev/null
}

case "${action}" in
  _run-start)
    # Executed in a separate bash process so `set -euo pipefail` is never
    # disabled by an outer `if` / `||` status check.
    if [[ ! -x "${kind_bin}" ]]; then
      tmp_bin="${kind_bin}.tmp.$$"
      rm -f "${tmp_bin}"
      curl --fail --silent --show-error --location \
        "https://github.com/kubernetes-sigs/kind/releases/download/${kind_version}/kind-linux-amd64" \
        --output "${tmp_bin}"
      echo "${kind_sha256}  ${tmp_bin}" | sha256sum -c
      chmod 0755 "${tmp_bin}"
      mv "${tmp_bin}" "${kind_bin}"
    fi
    "${kind_bin}" create cluster \
      --name "${cluster_name}" \
      --image "${kind_node_image}" \
      --wait 120s
    "${kind_bin}" get kubeconfig \
      --name "${cluster_name}" \
      --internal >"${kubeconfig_path}"
    chmod 0600 "${kubeconfig_path}"
    ;;

  _supervise-start)
    rc=0
    if bash "${script_path}" _run-start; then
      rc=0
    else
      rc=$?
    fi
    printf '%s\n' "${rc}" >"${rc_file}.tmp"
    mv "${rc_file}.tmp" "${rc_file}"
    exit "${rc}"
    ;;

  start)
    rm -rf "${state_dir}"
    mkdir -p "${state_dir}" "$(dirname "${kind_bin}")"
    if command -v setsid >/dev/null 2>&1; then
      setsid bash "${script_path}" _supervise-start </dev/null >"${log_file}" 2>&1 &
    else
      python3 -c 'import os, sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' \
        bash "${script_path}" _supervise-start </dev/null >"${log_file}" 2>&1 &
    fi
    printf '%s\n' "$!" >"${pid_file}"
    ;;

  wait)
    deadline=$((SECONDS + 240))
    while [[ ! -f "${rc_file}" ]]; do
      if (( SECONDS >= deadline )); then
        print_log_once
        echo "Timed out waiting for pinned Kubernetes API startup" >&2
        exit 1
      fi
      if [[ -f "${pid_file}" ]]; then
        bg_pid=$(cat "${pid_file}")
        if ! pgroup_alive "${bg_pid}" && [[ ! -f "${rc_file}" ]]; then
          sleep 1
          if [[ ! -f "${rc_file}" ]]; then
            print_log_once
            echo "Pinned Kubernetes API startup exited unexpectedly without status" >&2
            exit 1
          fi
        fi
      fi
      sleep 1
    done
    print_log_once
    rc=$(cat "${rc_file}")
    if [[ "${rc}" != "0" ]]; then
      echo "Pinned Kubernetes API startup failed with exit code ${rc}" >&2
      exit "${rc}"
    fi
    if [[ ! -r "${kubeconfig_path}" ]]; then
      echo "Expected kubeconfig was not created: ${kubeconfig_path}" >&2
      exit 1
    fi
    ;;

  delete)
    if [[ -f "${pid_file}" ]]; then
      bg_pid=$(cat "${pid_file}")
      if pgroup_alive "${bg_pid}"; then
        kill -TERM -- "-${bg_pid}" 2>/dev/null || kill -TERM "${bg_pid}" 2>/dev/null || true
        for _ in {1..10}; do
          pgroup_alive "${bg_pid}" || break
          sleep 1
        done
        if pgroup_alive "${bg_pid}"; then
          kill -KILL -- "-${bg_pid}" 2>/dev/null || kill -KILL "${bg_pid}" 2>/dev/null || true
          for _ in {1..5}; do
            pgroup_alive "${bg_pid}" || break
            sleep 1
          done
        fi
      fi
    fi
    print_log_once
    if [[ -x "${kind_bin}" ]]; then
      "${kind_bin}" delete cluster --name "${cluster_name}" || true
    fi
    rm -f "${kubeconfig_path}"
    ;;

  *)
    echo "unsupported action: ${action}" >&2
    exit 2
    ;;
esac
