#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Cut the network of one systemd service for a while. The rest of the computer
# keeps its connections. Packets are dropped silently, as with a bad line, and
# the cut ends by itself. docs/reliability-test.md explains the use.
set -eu

usage() {
	echo "usage: cut_network.sh SECONDS CONTROL_GROUP [HOST_TO_KEEP]" >&2
	exit 2
}

[ $# -eq 2 ] || [ $# -eq 3 ] || usage
seconds=$1
group=${2#/}
case $seconds in '' | *[!0-9]* | ????*) usage ;; esac
[ "$seconds" -ge 1 ] && [ "$seconds" -le 300 ] || usage
# Anything above a single service would cut off other programs as well.
case $group in *[!A-Za-z0-9@._/:-]* | *..*) usage ;; *.service | *.scope) ;; *) usage ;; esac
case ${group##*/} in user@*) usage ;; esac
if [ ! -d "/sys/fs/cgroup/$group" ]; then
	echo "this service is not running" >&2
	exit 1
fi

level=$(echo "$group" | tr -cd / | wc -c)
match="socket cgroupv2 level $((level + 1)) \"$group\""
keep_out='' keep_in=''
if [ $# -eq 3 ]; then
	addresses=$(getent ahosts "$3" | awk '{print $1}' | sort -u)
	[ -n "$addresses" ] || { echo "the host to keep has no address" >&2; exit 1; }
	for address in $addresses; do
		case $address in *:*) family=ip6 ;; *) family=ip ;; esac
		keep_out="$keep_out $match $family daddr $address accept;"
		keep_in="$keep_in $match $family saddr $address accept;"
	done
fi

lift() {
	trap - EXIT HUP INT TERM
	nft list table inet zalo_cut | awk '/drop/ {for (i = 1; i < NF; i++) if ($i == "packets") n += $(i + 1)} END {print n + 0 " packets dropped"}' || :
	nft delete table inet zalo_cut
	echo "$(date +%H:%M:%S) connection is back"
}

nft "table inet zalo_cut {
	chain out { type filter hook output priority 0; $keep_out $match counter drop; }
	chain in { type filter hook input priority 0; $keep_in $match counter drop; }
}"
trap lift EXIT
trap 'exit 1' HUP INT TERM
echo "$(date +%H:%M:%S) connection is cut for $seconds seconds"
sleep "$seconds" &
wait $!
