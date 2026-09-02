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

# Debian's Ganesha 4.3 build attempts optional D-Bus, rpcbind, and callback GSS
# integration even for a TCP-only NFSv4.1 sec=sys export. Filter only the exact
# verified failures rather than running unused daemons or lowering whole-component
# log levels. A FIFO keeps Ganesha as PID 1, preserving its signals and exit code.
log_pipe=/run/ganesha/stdout
mkfifo "$log_pipe"
sed -u \
  -e '/dbus_bus_get failed (/d' \
  -e '/dbus_connection_register_object_path called with no DBUS connection/d' \
  -e '/DBUS not initialized, service thread exiting/d' \
  -e '/getclnthandle: RPC: Unknown host/d' \
  -e '/svc_rqst_hook_events: .* direction in hook failed (/d' \
  -e '/Cannot register NFS V4 on TCP/d' \
  -e '/Cannot acquire credentials for principal nfs/d' \
  -e '/Configuration file does not specify default realm while getting default realm name/d' \
  -e '/gssd_refresh_krb5_machine_credential: no usable keytab entry found/d' \
  -e '/gssd_refresh_krb5_machine_credential failed (/d' \
  < "$log_pipe" &

exec /usr/bin/ganesha.nfsd -F -L STDOUT -f /run/ganesha/ganesha.conf > "$log_pipe" 2>&1
