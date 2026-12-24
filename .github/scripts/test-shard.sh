#!/bin/sh
# Prints the packages of one shard of a test suite, the slowest first, so that
# no long package starts last. Each package goes to the shard with the least
# work so far. One without a measured time counts as short, so a new package
# has a shard without any change here.
# Usage: test-shard.sh <race|image> <index>/<count> <package pattern>...
set -eu
suite=$1
shard=$2
shift 2
times=$(dirname "$0")/test-seconds.txt
module=$(go list -m)
packages=$(go list "$@")
timed=$(printf '%s\n' "$packages" | awk -v suite="$suite" -v module="$module/" '
	BEGIN {
		column = suite == "race" ? 2 : suite == "image" ? 3 : 0
		if (!column) { print "unknown suite: " suite > "/dev/stderr"; exit 2 }
	}
	FNR == NR { if ($0 !~ /^#/ && NF) seconds[$1] = $column; next }
	{
		name = index($0, module) == 1 ? substr($0, length(module) + 1) : $0
		time = name in seconds ? seconds[name] : 5
		if (time != "-") print time, $0
	}
' "$times" -)
ordered=$(printf '%s\n' "$timed" | LC_ALL=C sort -k1,1nr -k2,2)
printf '%s\n' "$ordered" | awk -v shard="$shard" '
	BEGIN {
		split(shard, part, "/")
		if (shard !~ /^[1-9][0-9]*\/[1-9][0-9]*$/ || part[1] + 0 > part[2] + 0) {
			print "not <index>/<count>: " shard > "/dev/stderr"
			failed = 1
			exit 2
		}
	}
	NF == 2 {
		least = 1
		for (i = 2; i <= part[2] + 0; i++) if (work[i] + 0 < work[least] + 0) least = i
		work[least] += $1
		if (least == part[1] + 0) { print $2; printed = 1 }
	}
	END {
		if (failed) exit 2
		if (!printed) { print "no package in shard " shard > "/dev/stderr"; exit 1 }
	}
'
