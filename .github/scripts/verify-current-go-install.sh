#!/bin/sh
set -eu

# In CI, validate the actual checked-out commit through Git's version resolver.
# On a Go release tag, resolve that version from the public repository instead.
source_dir="$(git rev-parse --show-toplevel)"
module=github.com/Gatienorti/current/current-go
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT HUP INT TERM
export GOWORK=off

case "${1:-local}" in
    local)
        version=v0.0.0-ci.${GITHUB_RUN_ID:-0}.${GITHUB_RUN_ATTEMPT:-0}.g$(git rev-parse --short=12 HEAD)
        git init --bare --quiet "$scratch/source.git"
        git -C "$scratch/source.git" fetch --quiet "$source_dir" HEAD
        git -C "$scratch/source.git" tag "current-go/$version" FETCH_HEAD
        export GOPRIVATE="$module"
        export GONOPROXY="$module"
        export GONOSUMDB="$module"
        export GIT_CONFIG_COUNT=2
        export GIT_CONFIG_KEY_0="url.file://$scratch/source.git.insteadOf"
        export GIT_CONFIG_VALUE_0=https://github.com/Gatienorti/current
        export GIT_CONFIG_KEY_1=protocol.file.allow
        export GIT_CONFIG_VALUE_1=always
        ;;
    current-go/v*)
        version="${1#current-go/}"
        ;;
    *)
        echo "Pass a current-go/v tag or local." >&2
        exit 1
        ;;
esac

mkdir "$scratch/consumer"
cd "$scratch/consumer"
go mod init example.com/current-release-check
# Build and exercise the hosted demo as a dependency of a fresh module with
# no replace directive or access to a workspace checkout.
go get "$module/cmd/demo@$version"
go build -o "$scratch/demo" "$module/cmd/demo"
export CURRENT_DEMO_STATE="$scratch/state"
export CURRENT_DEMO_PASSWORD=local-release-check-only
mkdir "$CURRENT_DEMO_STATE"
"$scratch/demo" migrate --force
"$scratch/demo" demo:seed
"$scratch/demo" queue:work --stop-when-empty
go list -m -f '{{.Version}}' "$module" | grep -Fx "$version"
