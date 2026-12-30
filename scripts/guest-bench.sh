# Runs inside the VM from scripts/bench.sh. Every line of raw data goes to /results.
export PODRUNTIME_BIN=/opt/podruntime PROBE_BIN=/opt/probe SERVER_BIN=/opt/modelserver
export PODRUNTIME_REQUIRE_CGROUP=1
CG=/sys/fs/cgroup/podruntime
B=/tmp/b
mkdir -p $B/rootfs/bin $B/models $B/sock
cp /opt/probe /opt/modelserver $B/rootfs/bin/
/opt/modelserver gen -dim 512 -layers 8 -out $B/models/model.bin
NS='"namespaces":[{"type":"pid"},{"type":"mount"},{"type":"uts"},{"type":"ipc"},{"type":"network"},{"type":"cgroup"}]'

# config ARGS_JSON RESOURCES_JSON MODELS_DIR [THREAD_HINTS]
config() {
	cat > $B/config.json <<JSON
{"process":{"args":$1},"root":{"path":"rootfs","readonly":true},"threadHints":${4:-true},
 "mounts":[{"destination":"/models","source":"$3","options":["ro"]},{"destination":"/run/pod","source":"sock"}],
 "linux":{$NS${2:+,\"resources\":$2}}}
JSON
}
flat() { tr -d '\n' < "$1" | sed 's/  */ /g'; }

echo "kernel $(uname -r), $(nproc) vCPUs, $(grep MemTotal /proc/meminfo)" > /results/env.txt
grep -m1 'model name' /proc/cpuinfo >> /results/env.txt

echo "== startup cost"
/opt/integration.test -test.run '^$' -test.bench Start -test.benchtime 100x -test.timeout 600s > /results/startup-vm.txt 2>&1
grep ms /results/startup-vm.txt

echo "== smallest limits a pod starts under (20 tries each)"
printf 'resource,limit,started\n' > /results/floors.csv
for mb in 1 2 3 4 5 6 8 12; do
	config '["/bin/probe","exit","0"]' "{\"memory\":{\"limit\":$((mb << 20))}}" models
	ok=0; for i in $(seq 20); do timeout 10 /opt/podruntime-nofloors run $B >/dev/null 2>&1 && ok=$((ok + 1)); done
	echo "memory_mb,$mb,$ok" >> /results/floors.csv
done
for n in 4 6 8 10 11 12 14 16 24; do
	config '["/bin/probe","exit","0"]' "{\"pids\":{\"limit\":$n}}" models
	ok=0; for i in $(seq 20); do timeout 10 /opt/podruntime-nofloors run $B >/dev/null 2>&1 && ok=$((ok + 1)); done
	echo "pids,$n,$ok" >> /results/floors.csv
done
cat /results/floors.csv

echo "== what PID 1 costs inside the limit"
config '["/bin/probe","sleep","3"]' '{"memory":{"limit":268435456}}' models
$PODRUNTIME_BIN run --id overhead $B & pid=$!
sleep 1.5
{
	echo "memory.current with PID 1 and an idle probe: $(cat $CG/overhead/memory.current)"
	for p in $(cat $CG/overhead/cgroup.procs); do
		echo "$(tr '\0' ' ' < /proc/$p/cmdline): $(grep -E 'RssAnon|Threads' /proc/$p/status | tr -s '\t\n' '  ')"
	done
} > /results/pid1.txt
wait $pid
cat /results/pid1.txt

# load LABEL CONCURRENCY CPU_QUOTA_OR_0 THREAD_HINTS
load() {
	res='{"memory":{"limit":536870912}}'
	[ "$3" != 0 ] && res="{\"memory\":{\"limit\":536870912},\"cpu\":{\"quota\":$3}}"
	config '["/bin/modelserver","serve"]' "$res" models $4
	rm -f $B/sock/model.sock
	$PODRUNTIME_BIN run --report /tmp/report.json $B 2>/tmp/pod.log & pid=$!
	out=$(/opt/loadgen -socket $B/sock/model.sock -c $2 -d 10s -warmup 2s -label "$1") || cat /tmp/pod.log
	kill -TERM $pid; wait $pid
	echo "{\"load\":$out,\"pod\":$(flat /tmp/report.json)}" >> /results/cpu.jsonl
	echo "$out" | sed 's/"server":.*//'
}
echo "== throughput under CPU limits, and thread pools sized to the limit or to the host"
for rep in 1 2 3; do
	for q in 50000 100000 200000 0; do load "sweep quota=$q rep=$rep" 4 $q true; done
	for q in 100000 200000; do
		for c in 1 4; do
			load "threads quota=$q hints=on c=$c rep=$rep" $c $q true
			load "threads quota=$q hints=off c=$c rep=$rep" $c $q false
		done
	done
done

echo "== who pays for the weights"
printf 'mode,cache,limit_mb,answered,exit,oom_killed,current_bytes,anon_bytes,file_bytes,peak_bytes\n' > /results/memory.csv
# weights MODE CACHE LIMIT_MB
weights() {
	flag=; [ $1 = mmap ] && flag=',"-mmap"'
	config "[\"/bin/modelserver\",\"serve\"$flag]" "{\"memory\":{\"limit\":$(($3 << 20))}}" /disk
	sync; echo 3 > /proc/sys/vm/drop_caches
	[ $2 = warm ] && cat /disk/model.bin > /dev/null
	rm -f $B/sock/model.sock
	$PODRUNTIME_BIN run --id mem --report /tmp/report.json $B 2>/tmp/pod.log & pid=$!
	# Stop waiting as soon as the pod is gone.
	answered=no; i=0
	while [ $i -lt 60 ] && kill -0 $pid 2>/dev/null; do
		/opt/loadgen -socket $B/sock/model.sock -once -wait 1s >/dev/null 2>&1 && { answered=yes; break; }
		i=$((i + 1))
	done
	cur=; anon=; file=
	if [ -d $CG/mem ]; then
		cur=$(cat $CG/mem/memory.current)
		anon=$(awk '$1=="anon"{print $2}' $CG/mem/memory.stat)
		file=$(awk '$1=="file"{print $2}' $CG/mem/memory.stat)
	fi
	kill -TERM $pid 2>/dev/null; wait $pid; code=$?
	oom=$(flat /tmp/report.json | sed 's/.*"oom_killed": \([a-z]*\).*/\1/')
	peak=$(flat /tmp/report.json | sed 's/.*"memory_peak_bytes": \([0-9]*\).*/\1/')
	echo "$1,$2,$3,$answered,$code,$oom,$cur,$anon,$file,$peak" >> /results/memory.csv
}
for rep in 1 2; do
	for mode in read mmap; do
		for cache in cold warm; do
			weights $mode $cache 1024
			weights $mode $cache 128
		done
	done
done
cat /results/memory.csv
