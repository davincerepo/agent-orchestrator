package daemonmeta

// ServiceName identifies the AO daemon in loopback health/readiness probes.
// The CLI uses it with the reported PID to avoid signaling an unrelated process
// when a stale run-file's PID has been reused.
const ServiceName = "agent-orchestrator-daemon"

// BuildNumber is stamped by the Fleet packager with -ldflags. It is shared by
// local CLI version output and the running daemon's health probes.
var BuildNumber = ""
