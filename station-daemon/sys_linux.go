//go:build linux

package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func setPdeathsig(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}

func prioritizeDaemon(pid int) error {
	// Keep UDP receiver + playback loop strongly ahead of nice-0 background daemons (maind/quasar-bridge).
	return syscall.Setpriority(syscall.PRIO_PROCESS, pid, -12)
}

func prioritizePlayback(pid int) error {
	// Keep aplay ahead of both system daemons and station-rx's background FFT without RT scheduling.
	return syscall.Setpriority(syscall.PRIO_PROCESS, pid, -18)
}

// ensureLowLatAsoundMount reversibly bind-mounts /data/audiosync/asound.lowlat.conf (dmix 1920/480)
// onto /etc/asound.conf (stock 4096/1024) and cleanly respawns maind --mediad (supervised by
// quasar_launcher2) ONLY when newly mounted so both Alice and aplay share the 1920/480 dmix IPC.
func ensureLowLatAsoundMount() {
	const src = "/data/audiosync/asound.lowlat.conf"
	const dst = "/etc/asound.conf"
	if _, err := os.Stat(src); err != nil {
		return
	}
	if mounts, err := os.ReadFile("/proc/mounts"); err == nil {
		if strings.Contains(string(mounts), " /etc/asound.conf ") {
			return // Already mounted cleanly
		}
	}
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		logf("[alsa-init] bind-mount %s -> %s skipped: %v\n", src, dst, err)
		return
	}
	logf("[alsa-init] bind-mounted %s -> %s (dmix 1920/480)\n", src, dst)

	// Respawn maind --mediad so it opens the new 1920/480 dmix_spk IPC cleanly (quasar_launcher2 restarts it in <1s)
	out, err := exec.Command("sh", "-c", `ps | grep "maind --mediad" | grep -v grep | awk '{print $1}'`).Output()
	if err == nil {
		for _, pidStr := range strings.Fields(string(out)) {
			_ = exec.Command("kill", "-9", pidStr).Run()
		}
		if len(strings.Fields(string(out))) > 0 {
			time.Sleep(1500 * time.Millisecond)
			logf("[alsa-init] respawned maind --mediad for 1920/480 dmix IPC alignment\n")
		}
	}
}
