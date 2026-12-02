#!/usr/bin/env bash
# Read usage in the existing ACK node's host mount namespace.
set -euo pipefail

readonly cri_path=/var/log/pods
cache_path=${CACHE_PATH:-/var/lib/kube-system-logtail-ds/checkpoint}
warn_percent=
limit_reached=false

fail() { printf 'CROLord node capacity: %s\n' "$*" >&2; exit 1; }
usage() { printf 'Usage: check-capacity.sh [--cache-path PATH] [--warn-percent 1-100]\n'; }

while (( $# > 0 )); do
    case "$1" in
        --cache-path) [[ $# -gt 1 ]] || fail 'missing cache path'; cache_path=$2 ;;
        --warn-percent) [[ $# -gt 1 ]] || fail 'missing warning percentage'; warn_percent=$2 ;;
        -h|--help) usage; exit 0 ;;
        *) usage >&2; fail "unknown argument: $1" ;;
    esac
    shift 2
done
[[ "$cache_path" =~ ^/var/(lib|log)/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$ ]] ||
    fail 'cache path must be a directory below /var/lib or /var/log'
[[ "$cache_path" != "$cri_path" && "$cache_path" != "$cri_path/"* ]] ||
    fail 'cache path must be outside the CRI log directory'
[[ -z "$warn_percent" || "$warn_percent" =~ ^([1-9][0-9]?|100)$ ]] ||
    fail 'warning percentage must be between 1 and 100'

swap_count=$(awk 'NR == 1 {valid = ($1 == "Filename")} NR > 1 && NF {count++}
                 END {if (!valid) exit 1; print count+0}' /proc/swaps) ||
    fail 'cannot inspect node swap'
[[ "$swap_count" == 0 ]] || fail 'node swap is active'
available_kib=$(awk '$1 == "MemAvailable:" {print $2}' /proc/meminfo) ||
    fail 'cannot inspect available node memory'
[[ "$available_kib" =~ ^[0-9]+$ ]] || fail 'node does not report MemAvailable'

read_mount() {
    local name=$1 path=$2 fs options usage blocks free_blocks block_size inodes free_inodes
    local used_blocks used_inodes
    [[ $(realpath -m -- "$path") == "$path" ]] || fail "$path is not canonical"
    fs=$(findmnt -nro FSTYPE --mountpoint "$path") || fail "no exact mount at $path"
    [[ "$fs" == tmpfs ]] || fail "$path is not a single tmpfs mount"
    options=$(findmnt -nro OPTIONS --mountpoint "$path") || fail "cannot inspect mount options for $path"
    [[ ",$options," == *,rw,* ]] || fail "$path is not writable"
    usage=$(stat -f -c '%b %f %S %c %d' -- "$path") || fail "cannot read filesystem counters for $path"
    read -r blocks free_blocks block_size inodes free_inodes <<< "$usage"
    [[ "$blocks $free_blocks $block_size $inodes $free_inodes" =~ ^[0-9]+\ [0-9]+\ [0-9]+\ [0-9]+\ [0-9]+$ ]] ||
        fail "invalid filesystem counters for $path"
    (( blocks > 0 && block_size > 0 && inodes > 0 && free_blocks <= blocks && free_inodes <= inodes )) ||
        fail "$path does not report bounded filesystem counters"
    used_blocks=$((blocks - free_blocks))
    used_inodes=$((inodes - free_inodes))
    printf '%s\t%s\t%d\t%d\t%d%%\t%d\t%d\t%d%%\n' \
        "$name" "$path" "$((used_blocks * block_size))" "$((blocks * block_size))" \
        "$((used_blocks * 100 / blocks))" "$used_inodes" "$inodes" "$((used_inodes * 100 / inodes))"
    if [[ -n "$warn_percent" ]] &&
        (( used_blocks * 100 >= blocks * warn_percent || used_inodes * 100 >= inodes * warn_percent )); then
        limit_reached=true
        printf 'CROLord node capacity: %s reached %s%% byte or inode usage\n' "$path" "$warn_percent" >&2
    fi
}

printf 'Swap: disabled\nNode memory available: %s KiB\n' "$available_kib"
printf 'MOUNT\tPATH\tUSED_BYTES\tTOTAL_BYTES\tBYTE_USE\tUSED_INODES\tTOTAL_INODES\tINODE_USE\n'
read_mount CRI "$cri_path"
read_mount COLLECTOR_CACHE "$cache_path"
if [[ "$limit_reached" == true ]]; then
    exit 2
fi
