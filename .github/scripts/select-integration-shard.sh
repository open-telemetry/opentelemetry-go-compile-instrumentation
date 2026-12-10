#!/bin/bash

# Copyright The OpenTelemetry Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
export LC_ALL=C
DEFAULT_WEIGHT=10

if [[ $# -lt 2 || $# -gt 3 || ! $1 =~ ^(0|[1-9][0-9]*)$ || ! $2 =~ ^[1-9][0-9]*$ ]]; then
    echo "Usage: $0 <shard_index> <shard_total> [weights_file]" >&2
    exit 1
fi
if (( $1 >= $2 )); then
    echo "shard_index must be less than shard_total" >&2
    exit 1
fi
weights_file=${3:-$(dirname "$0")/integration-shard-weights.txt}

awk -v default_weight="$DEFAULT_WEIGHT" '
    FILENAME == ARGV[1] { if ($0 !~ /^#/ && NF == 2) weights[$1] = $2; next }
    NF { print $1, ($1 in weights ? weights[$1] : default_weight) }
' "$weights_file" - |
    sort -k2,2nr -k1,1 |
    awk -v selected="$1" -v total="$2" '
        {
            shard = 0
            for (i = 1; i < total; i++)
                if (load[i] < load[shard]) shard = i
            load[shard] += $2
            if (shard == selected) print $1
        }
    ' |
    sort |
    awk '{ names = names (NR > 1 ? "|" : "") $0 } END { print (NR ? "^(" names ")$" : "^$") }'
