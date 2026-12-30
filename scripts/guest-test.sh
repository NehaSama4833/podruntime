# Runs inside the VM from scripts/vm.sh.
export PODRUNTIME_BIN=/opt/podruntime PROBE_BIN=/opt/probe SERVER_BIN=/opt/modelserver LOADGEN_BIN=/opt/loadgen
export PODRUNTIME_REQUIRE_CGROUP=1
{
	echo "kernel: $(uname -r)"
	echo "cgroup2 controllers: $(cat /sys/fs/cgroup/cgroup.controllers)"
	/opt/integration.test -test.v -test.timeout 600s
} > /results/integration.log 2>&1
status=$?
cat /results/integration.log
exit $status
