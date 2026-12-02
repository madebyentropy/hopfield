#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ $EUID == 0 && $(hostname -s) == hub-tnl-ci && -f /var/lib/tnl-ci-ready ]] || exit 1
[[ $# == 0 ]] || { echo 'registration token must be supplied on stdin' >&2; exit 1; }
IFS= read -r token
[[ $token =~ ^[A-Za-z0-9_]+$ ]] || { echo 'invalid registration token' >&2; exit 1; }

# keep auto-updates enabled; verify the initial runner archive against its release.
version=2.338.2
checksum=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
archive="/root/actions-runner-linux-x64-$version.tar.gz"
curl --fail --location --retry 3 \
  "https://github.com/actions/runner/releases/download/v$version/actions-runner-linux-x64-$version.tar.gz" \
  -o "$archive"
printf '%s  %s\n' "$checksum" "$archive" | sha256sum --check -
for slot in $(seq -w 1 8); do
  user="runner$slot"
  directory="/opt/actions-runner/$slot"
  # do not overwrite a registered runner or silently replace a GitHub record.
  (
    cd "$directory"
    if [[ ! -f .runner ]]; then
      tar -xzf "$archive" --directory "$directory"
      chown -R "$user:$user" "$directory"
      if [[ $slot == 1 ]]; then ./bin/installdependencies.sh; fi
      # config.sh accepts the token via an environment variable, not a process argument.
      ACTIONS_RUNNER_INPUT_TOKEN="$token" runuser --user "$user" -- \
        ./config.sh --unattended --url https://github.com/madebyentropy \
        --runnergroup hub-ci --name "hub-tnl-$slot" --labels tnl-hub --work _work
    fi
    if ! grep -q '^GOMAXPROCS=' .env; then
      cat >> .env <<ENV
GOMAXPROCS=2
GOFLAGS=-p=2
ImageOS=ubuntu24
RUNNER_TOOL_CACHE=/home/$user/_tool
ENV
    fi
    if [[ ! -f .service ]]; then ./svc.sh install "$user"; fi
    ./svc.sh start
  )
done
unset token ACTIONS_RUNNER_INPUT_TOKEN
