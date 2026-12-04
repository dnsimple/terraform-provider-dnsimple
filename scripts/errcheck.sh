#!/usr/bin/env bash

# Check for unchecked errors
set -uo pipefail

# Pinned so every machine and CI run checks against the same rules.
ERRCHECK_VERSION="v1.30.0"

echo "==> Checking for unchecked errors..."

# `go run pkg@version` builds errcheck outside this module: it never edits go.mod or
# go.sum, and does not depend on errcheck or GOPATH/bin being on PATH.
#
# errcheck's own exit status decides the result, so a tool failure (for example, being
# unable to load packages) fails the check instead of passing it with no output.
if ! go run "github.com/kisielk/errcheck@${ERRCHECK_VERSION}" \
    -ignoretests \
    -ignore 'github.com/hashicorp/terraform/helper/schema:Set' \
    -ignore 'bytes:.*' \
    -ignore 'io:Close|Write' \
    $(go list ./... | grep -v /vendor/); then
    echo 'Unchecked errors found, or errcheck failed to run (see above).'
    echo "Please handle returned errors. You can check directly with \`make errcheck\`"
    exit 1
fi

exit 0
