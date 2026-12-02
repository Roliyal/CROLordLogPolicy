#!/usr/bin/env bash
# Stage bounded tmpfs on the existing ACK layout. A separate reboot activates it.
set -euo pipefail

readonly cri=/var/log/pods
readonly cache=/var/lib/kube-system-logtail-ds/checkpoint
readonly original_cri=/var/lib/container/log
readonly cri_mib=256 cache_mib=512 inodes=65536
readonly state=/var/lib/crolord-existing-node-tmpfs
readonly verifier=/usr/local/libexec/crolord-existing-node-tmpfs-verify
readonly fstab=/etc/fstab
dropins=(/etc/systemd/system/containerd.service.d/40-crolord-existing-tmpfs.conf
         /etc/systemd/system/kubelet.service.d/40-crolord-existing-tmpfs.conf)

fail() { printf 'CROLord existing node: %s\n' "$*" >&2; exit 1; }

require_no_swap() {
  local count
  count=$(awk 'NR>1 && NF {n++} END {print n+0}' /proc/swaps)
  [[ $count == 0 ]] || fail 'swap is active'
}

verify_mount() {
  local dir=$1 mib=$2 fs usage blocks size files options
  [[ -d $dir && $(realpath -m -- "$dir") == "$dir" ]] || fail "invalid directory $dir"
  fs=$(findmnt -nro FSTYPE --mountpoint "$dir") || fail "no mount at $dir"
  [[ $fs == tmpfs ]] || fail "$dir is not a single tmpfs mount"
  options=$(findmnt -nro OPTIONS --mountpoint "$dir")
  [[ ",$options," == *,rw,* ]] || fail "$dir is not writable"
  usage=$(stat -f -c '%b %S %c' -- "$dir")
  read -r blocks size files <<< "$usage"
  (( blocks * size == mib * 1048576 && files == inodes )) || fail "incorrect limits on $dir"
}

check_original() {
  local cur_boot source current backing fs
  cur_boot=$(< /proc/sys/kernel/random/boot_id)
  [[ $1 =~ ^[a-f0-9-]{36}$ && $cur_boot == "$1" ]] || fail 'local Boot ID differs from the ACK node'
  [[ -d /run/systemd/system && -f $fstab && ! -L $fstab ]] || fail 'requires systemd and regular /etc/fstab'
  [[ $(readlink /proc/self/ns/mnt) == "$(readlink /proc/1/ns/mnt)" ]] || fail 'run in the host mount namespace'
  [[ -d $cri && -d $cache && -d $original_cri ]] || fail 'expected CRI directories do not exist'
  for current in "$cri" "$cache" "$original_cri"; do
    [[ $(realpath -m -- "$current") == "$current" ]] || fail "symlink in $current"
  done
  [[ $(findmnt -nro FSTYPE --mountpoint "$cri") == ext4 ]] || fail 'expected the original ext4 CRI mount'
  if findmnt -nro FSTYPE --mountpoint "$cache" >/dev/null; then
    fail 'collector cache already has a separate mount'
  fi
  fs=$(findmnt -nro FSTYPE --target "$cache")
  [[ $fs == ext4 ]] || fail 'expected ext4 beneath the collector cache'
  source=$(stat -Lc '%d:%i' -- "$original_cri")
  backing=$(stat -Lc '%d:%i' -- "$cri")
  [[ $source == "$backing" ]] || fail 'CRI mount does not refer to /var/lib/container/log'
  require_no_swap
  local memory_kib
  memory_kib=$(awk '/^MemTotal:/ {print $2}' /proc/meminfo)
  [[ $memory_kib =~ ^[1-9][0-9]*$ ]] || fail 'cannot determine physical memory'
  (( (cri_mib + cache_mib) * 1024 < memory_kib )) || fail 'tmpfs ceilings exceed node memory'
  findmnt -n -o TARGET,SOURCE,FSTYPE --target "$cri"
  findmnt -n -o TARGET,SOURCE,FSTYPE --target "$cache"
}

render_fstab() {
  awk -v cri="$cri" -v cache="$cache" -v source="$original_cri" \
    -v cri_mib="$cri_mib" -v cache_mib="$cache_mib" -v inodes="$inodes" '
    function mount(path, mib) {
      printf "tmpfs\t%s\ttmpfs\trw,nodev,nosuid,noexec,nofail,mode=0755,size=%dm,nr_inodes=%d\t0\t0\n", path, mib, inodes
    }
    /^[[:space:]]*#/ || NF == 0 {print; next}
    $2 == cache {cache_rows++; next}
    $2 == cri {
      cri_rows++
      if ($1 == source && $3 == "none" && $4 == "defaults,bind") {matched++; mount(cri, cri_mib)}
      next
    }
    {print}
    END {
      if (cri_rows != 1 || matched != 1 || cache_rows != 0) exit 1
      mount(cache, cache_mib)
    }
  ' "$1"
}

stage_cleanup() {
  local status=$?
  trap - EXIT
  if (( status != 0 )) && ! cmp -s -- "$fstab" "$state/fstab.after"; then
    for file in "${installed[@]}"; do rm -f -- "$file"; done
    printf 'Staging stopped before replacing fstab. Backup directory: %s\n' "$state" >&2
    if [[ -s $state/fstab.before && -s $state/fstab.after ]]; then
      printf 'Remove or move the backup directory after reviewing it, or use rollback.\n' >&2
    fi
  fi
  rm -f -- "$candidate"
  exit "$status"
}

stage() {
  check_original "$1"
  [[ ! -e $state && ! -L $state ]] || fail "state directory already exists at $state; use rollback or inspect it"
  [[ ! -e /usr/local/libexec/ack-memory-logs-verify ]] || fail 'the stock node bootstrap already installed a verifier'
  for file in "$verifier" "${dropins[@]}"; do
    [[ ! -e $file && ! -L $file ]] || fail "refusing to replace $file"
  done
  for mount_dir in "$cri" "$cache"; do
    local unit
    unit=$(systemd-escape --path --suffix=mount "$mount_dir")
    for prefix in /etc/systemd/system /run/systemd/system /usr/lib/systemd/system; do
      [[ ! -e $prefix/$unit ]] || fail "conflicting systemd file $prefix/$unit"
    done
  done

  install -d -m 0700 -- "$state"
  cp -a -- "$fstab" "$state/fstab.before"
  cp -a -- /etc/machine-id "$state/machine-id"
  candidate=$(mktemp /etc/.crolord-fstab.XXXXXX)
  installed=()
  trap stage_cleanup EXIT
  cp --preserve=all -- "$fstab" "$candidate"
  render_fstab "$state/fstab.before" > "$candidate" || fail 'fstab does not have exactly the expected bind entry'
  findmnt --verify --tab-file "$candidate"
  cp -a -- "$candidate" "$state/fstab.after"

  local cri_unit cache_unit
  cri_unit=$(systemd-escape --path --suffix=mount "$cri")
  cache_unit=$(systemd-escape --path --suffix=mount "$cache")
  printf '[Unit]\nBindsTo=%s %s\nAfter=%s %s\n\n[Service]\nExecStartPre=%s --quiet\n' \
    "$cri_unit" "$cache_unit" "$cri_unit" "$cache_unit" "$verifier" > "$state/runtime.conf"
  install -D -m 0755 -- "${BASH_SOURCE[0]}" "$verifier"
  installed+=("$verifier")
  cp -a -- "$verifier" "$state/verifier"
  for file in "${dropins[@]}"; do
    install -D -m 0644 -- "$state/runtime.conf" "$file"
    installed+=("$file")
  done
  cmp -s -- "$fstab" "$state/fstab.before" || fail 'fstab changed during staging'
  mv -f -- "$candidate" "$fstab"
  printf 'Staged. Original fstab: %s/fstab.before. Activate by normal reboot during maintenance.\n' "$state"
}

rollback() {
  [[ -s $state/fstab.before && -s $state/fstab.after ]] || fail 'missing the before/after fstab snapshots'
  cmp -s -- /etc/machine-id "$state/machine-id" || fail 'the backup is from a different ECS instance'
  if ! cmp -s -- "$fstab" "$state/fstab.after" && ! cmp -s -- "$fstab" "$state/fstab.before"; then
    fail 'fstab was edited after staging; reconcile the snapshots manually'
  fi
  for file in "${dropins[@]}"; do
    [[ ! -e $file ]] || cmp -s -- "$file" "$state/runtime.conf" || fail "unexpected contents in $file"
  done
  [[ ! -e $verifier ]] || cmp -s -- "$verifier" "$state/verifier" || fail "unexpected contents in $verifier"

  local restore
  restore=$(mktemp /etc/.crolord-fstab.XXXXXX)
  cp --preserve=all -- "$state/fstab.before" "$restore"
  mv -f -- "$restore" "$fstab"
  rm -f -- "$verifier" "${dropins[@]}"
  printf 'Original fstab restored on disk. Reboot normally to restore the original mounts. Backups remain in %s.\n' "$state"
}

case ${1:-} in
  check|stage)
    [[ $# == 2 && $(id -u) == 0 ]] || fail 'usage: sudo bash existing-node-tmpfs.sh check|stage ACK_NODE_BOOT_ID'
    if [[ $1 == check ]]; then
      check_original "$2"
      render_fstab "$fstab" >/dev/null || fail 'unexpected fstab layout'
      printf 'Existing ACK layout verified. No files changed.\n'
    else
      exec 9>/run/lock/crolord-existing-node-tmpfs.lock
      flock -n 9 || fail 'another staging or rollback process is running'
      stage "$2"
    fi
    ;;
  --json|--quiet)
    [[ $# == 1 ]] || fail 'usage: existing-node-tmpfs.sh --json|--quiet'
    require_no_swap
    verify_mount "$cri" "$cri_mib"
    verify_mount "$cache" "$cache_mib"
    if [[ $1 == --json ]]; then
      printf '{"schemaVersion":1,"bootID":"%s","criPath":"%s","cachePath":"%s","swapDisabled":true,"cri":{"filesystem":"tmpfs","bytes":%s,"inodes":%s},"cache":{"filesystem":"tmpfs","bytes":%s,"inodes":%s}}\n' \
        "$(< /proc/sys/kernel/random/boot_id)" "$cri" "$cache" "$((cri_mib * 1048576))" "$inodes" \
        "$((cache_mib * 1048576))" "$inodes"
    fi
    ;;
  rollback)
    [[ $# == 1 && $(id -u) == 0 ]] || fail 'usage: sudo bash existing-node-tmpfs.sh rollback'
    exec 9>/run/lock/crolord-existing-node-tmpfs.lock
    flock -n 9 || fail 'another staging or rollback process is running'
    rollback
    ;;
  *) fail 'usage: existing-node-tmpfs.sh check|stage ACK_NODE_BOOT_ID, --json, or rollback' ;;
esac
