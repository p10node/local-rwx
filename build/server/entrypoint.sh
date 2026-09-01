#!/bin/sh
set -eu

state_dir=/export/.local-rwx
fsid_file=$state_dir/shared-export-fsid
mkdir -p "$state_dir/ganesha-recov" /export/shared /run/ganesha

fsid=${LOCAL_RWX_FSID:-}
if [ -z "$fsid" ]; then
  if [ -s "$fsid_file" ]; then
    fsid=$(cat "$fsid_file")
  else
    # Shared mode has one export for many PVs, so its identity cannot come from any one
    # PV UID. Generate it once and persist it beside the data and NFSv4 recovery state.
    hex=$(cat /proc/sys/kernel/random/uuid | sha256sum | cut -c1-8)
    fsid=$((0x$hex % 65534 + 1))
    tmp=$fsid_file.tmp.$$
    umask 077
    printf '%s\n' "$fsid" > "$tmp"
    mv "$tmp" "$fsid_file"
  fi
fi
case "$fsid" in
  ''|*[!0-9]*) echo "LOCAL_RWX_FSID must be a positive integer" >&2; exit 64 ;;
esac
[ "$fsid" -gt 0 ] || { echo "LOCAL_RWX_FSID must be greater than zero" >&2; exit 64; }

chmod 0777 /export /export/shared
ln -sf /proc/mounts /etc/mtab
squash=Root_Squash
case "${LOCAL_RWX_ROOT_SQUASH:-true}" in
  true) ;;
  false) squash=No_Root_Squash ;;
  *) echo "LOCAL_RWX_ROOT_SQUASH must be true or false" >&2; exit 64 ;;
esac
sed -e "s/{{FSID}}/${fsid}/g" -e "s/{{SQUASH}}/${squash}/g" \
  /etc/ganesha/ganesha.conf.template > /run/ganesha/ganesha.conf

exec /usr/bin/ganesha.nfsd -F -L STDOUT -f /run/ganesha/ganesha.conf
