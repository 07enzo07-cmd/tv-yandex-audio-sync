package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	fcntlSetPipe  = 1031   // F_SETPIPE_SZ on Linux
	ioctlFionread = 0x541B // FIONREAD on Linux
	hwGuardFrames = hwStartMs * 48
	hwGuardMaxGap = 300 * time.Millisecond
)

func getInitialDelayMs() (int, bool) {
	target := 65 // Safe low-latency default for webOS (dmix 1920/480 + aplay 1440/480)
	data, err := os.ReadFile("/data/audiosync/delay_ms")
	if err == nil {
		str := strings.TrimSpace(string(data))
		if val, err := strconv.Atoi(str); err == nil && val >= defaultMinStationMs && val <= maxStationMs {
			return val, true
		}
	}
	return target, false
}

func isClosedLoopEnabled() bool {
	data, err := os.ReadFile("/data/audiosync/auto_control")
	if err != nil {
		return true // Default ON in v3
	}
	str := strings.TrimSpace(string(data))
	return str == "1" || strings.EqualFold(str, "true") || strings.EqualFold(str, "closed_loop")
}

func isTvActuatorEnabled() bool {
	data, err := os.ReadFile("/data/audiosync/tv_actuator_enabled")
	if err != nil {
		return false // Disabled by default on VOX (Phase 0.3 showed avSyncSpeaker is not post-tap)
	}
	str := strings.TrimSpace(string(data))
	return str == "1" || strings.EqualFold(str, "true")
}

func isExclusiveHwAllowed() bool {
	data, err := os.ReadFile("/data/audiosync/allow_hw_exclusive")
	if err != nil {
		return false // Default OFF: keep ALSA dmix shared so Alice/Gemini can speak during HDMI playback
	}
	str := strings.TrimSpace(string(data))
	return str == "1" || strings.EqualFold(str, "true")
}

func getConfiguredPeerIP() string {
	data, err := os.ReadFile("/data/audiosync/peer_ip")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

type Player struct {
	alsaXruns  atomic.Uint64
	writeSince time.Time
	mu         sync.Mutex
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	pipeFd     uintptr
	pid        int
	running    bool
	hwMode     bool
	exitedCh   chan error
}

func isStockDmixActive() bool {
	_, err := os.Stat("/data/audiosync/asound.lowlat.conf")
	return err != nil
}

var aliceLedPaths = []string{
	"/sys/class/leds/mini2:blue:ring1/brightness",
	"/sys/class/leds/mini2:blue:ring4/brightness",
	"/sys/class/leds/mini2:green:ring1/brightness",
	"/sys/class/leds/mini2:green:ring4/brightness",
}

// readAliceLedActive checks blue/green ring LEDs (ignoring red mic-mute LED).
func readAliceLedActive() bool {
	var buf [8]byte
	for _, p := range aliceLedPaths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		n, _ := f.Read(buf[:])
		_ = f.Close()
		for i := 0; i < n; i++ {
			if buf[i] >= '1' && buf[i] <= '9' {
				return true
			}
		}
	}
	return false
}

// aliceLedTracker pauses exclusive hw:0,0 playback while Alice's LED ring is lit
// (listening/thinking/speaking) and holds off 1.2s after it turns off before resuming.
type aliceLedTracker struct {
	paused    bool
	lastLitAt time.Time
	holdoff   time.Duration
}

func (t *aliceLedTracker) Update(now time.Time, ledOn, hwModeActive bool) bool {
	if t.holdoff <= 0 {
		t.holdoff = 1200 * time.Millisecond
	}
	if ledOn {
		t.lastLitAt = now
		if hwModeActive {
			t.paused = true
		}
		return t.paused
	}
	if t.paused && now.Sub(t.lastLitAt) >= t.holdoff {
		t.paused = false
	}
	return t.paused
}

func dmixAplayBufferFrames(targetDelayMs int) int {
	if targetDelayMs >= 80 {
		return 1920 // 40 ms (4x480), matches dmix_spk slave ring 1:1 when headroom allows
	}
	return 1440 // 30 ms (3x480) for ultra-low-latency bare TV speakers
}

// StartWithFallback launches aplay in direct hw:0,0 low-latency mode when wantHw is true.
// If hw:0,0 is busy (e.g. Alice is speaking) or exits during startup, it automatically
// falls back to 'default' (dmix 1920/480) and returns actualHw=false.
func (p *Player) StartWithFallback(wantHw bool, targetDelayMs int, stockDmix bool) (actualHw bool, err error) {
	if wantHw {
		if err := p.startDevice(true, targetDelayMs, stockDmix); err == nil {
			p.mu.Lock()
			ch := p.exitedCh
			p.mu.Unlock()
			select {
			case exitErr := <-ch:
				logf("[station-rx] hw:0,0 busy/exited early (%v) -> falling back to default (dmix)\n", exitErr)
				p.Stop()
			case <-time.After(40 * time.Millisecond):
				return true, nil
			}
		} else {
			logf("[station-rx] hw:0,0 start error (%v) -> falling back to default (dmix)\n", err)
		}
	}
	err = p.startDevice(false, targetDelayMs, stockDmix)
	return false, err
}

func (p *Player) startDevice(hwMode bool, targetDelayMs int, stockDmix bool) error {
	p.Stop()

	p.mu.Lock()
	defer p.mu.Unlock()

	var args []string
	if hwMode {
		// One ALSA period per SYN3 frame, with extra space for scheduling jitter.
		args = []string{
			"-D", "hw:0,0",
			fmt.Sprintf("--buffer-size=%d", hwBufferMs*48),
			fmt.Sprintf("--period-size=%d", hwPeriodMs*48),
			"-R", strconv.Itoa(hwStartMs * 1000),
			"-t", "raw",
			"-f", "S16_LE",
			"-r", "48000",
			"-c", "2",
			"-",
		}
	} else if stockDmix {
		// Stock Yandex Station Mini 2 dmix (7680/960): use 2880/960 (60 ms buf = 3x 20 ms periods)
		// so H ≈ 92 ms and targetQ stays ~43 ms at dst=135 ms (well above 21.3 ms 4KB pipe).
		args = []string{
			"-D", "default",
			"--buffer-size=2880",
			"--period-size=960",
			"-R", "40000",
			"-t", "raw",
			"-f", "S16_LE",
			"-r", "48000",
			"-c", "2",
			"-",
		}
	} else {
		// Low-latency dmix (1920/480 = 40 ms buffer, 10 ms period)
		bufFrames := dmixAplayBufferFrames(targetDelayMs)
		startThreshUs := "20000"
		if bufFrames >= 1920 {
			startThreshUs = "30000" // 3 full 10 ms periods pre-filled before trigger
		}
		args = []string{
			"-D", "default",
			fmt.Sprintf("--buffer-size=%d", bufFrames),
			"--period-size=480",
			"-R", startThreshUs,
			"-t", "raw",
			"-f", "S16_LE",
			"-r", "48000",
			"-c", "2",
			"-",
		}
	}
	cmd := exec.Command("/usr/bin/aplay", args...)
	setPdeathsig(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}

	var fd uintptr
	if file, ok := stdin.(*os.File); ok {
		fd = file.Fd()
		_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, fd, fcntlSetPipe, 4096)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}

	if err := prioritizePlayback(cmd.Process.Pid); err != nil {
		logf("[aplay-priority] %v\n", err)
	}

	exitedCh := make(chan error, 1)
	go func(c *exec.Cmd, ch chan error) {
		ch <- c.Wait()
	}(cmd, exitedCh)

	// Parse aplay stderr for real ALSA XRUNs and errors
	go func(r io.ReadCloser) {
		defer r.Close()
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := sc.Text()
			low := strings.ToLower(line)
			if strings.Contains(low, "underrun") || strings.Contains(low, "xrun") {
				p.alsaXruns.Add(1)
				logf("[alsa-xrun] %s\n", line)
			} else if strings.Contains(low, "error") || strings.Contains(low, "failed") || strings.Contains(low, "invalid") || strings.Contains(low, "busy") {
				logf("[aplay-err] %s\n", line)
			}
		}
	}(stderrPipe)

	p.cmd = cmd
	p.stdin = stdin
	p.pipeFd = fd
	p.pid = cmd.Process.Pid
	p.running = true
	p.hwMode = hwMode
	p.exitedCh = exitedCh
	return nil
}

func (p *Player) IsHwMode() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hwMode
}

func (p *Player) AlsaXruns() uint64 {
	return p.alsaXruns.Load()
}

func (p *Player) PipeQueuedBytes() int {
	p.mu.Lock()
	if !p.running || p.pipeFd == 0 {
		p.mu.Unlock()
		return 0
	}
	fd := p.pipeFd
	p.mu.Unlock()

	var bytesInPipe int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlFionread, uintptr(unsafe.Pointer(&bytesInPipe)))
	if errno != 0 || bytesInPipe < 0 {
		return 0
	}
	return int(bytesInPipe)
}

// hwNeedsConcealment is only checked while the decoder's queue is empty.
// A pipe with a full period can still feed aplay. The hardware delay also
// includes any PCM already written to ALSA, which FIONREAD cannot see.
func (p *Player) hwNeedsConcealment() bool {
	if p.PipeQueuedBytes() >= hwPeriodMs*192 {
		return false
	}
	status, err := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	if err != nil {
		return false
	}
	return hwPCMNearlyEmpty(string(status))
}

func hwPCMNearlyEmpty(status string) bool {
	state, _, _ := strings.Cut(status, "\n")
	if strings.TrimSpace(strings.TrimPrefix(state, "state:")) != "RUNNING" {
		return false
	}
	for _, line := range strings.Split(status, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(key) == "delay" {
			frames, err := strconv.Atoi(strings.TrimSpace(value))
			return err == nil && frames >= 0 && frames <= hwGuardFrames
		}
	}
	return false
}

func (p *Player) Write(data []byte) error {
	p.mu.Lock()
	if !p.running || p.stdin == nil {
		p.mu.Unlock()
		return fmt.Errorf("player not running")
	}
	w := p.stdin
	p.writeSince = time.Now()
	p.mu.Unlock()

	_, err := w.Write(data)
	p.mu.Lock()
	if p.stdin == w {
		p.writeSince = time.Time{}
	}
	p.mu.Unlock()
	return err
}

func (p *Player) Stop() {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	p.running = false
	p.hwMode = false
	p.writeSince = time.Time{}
	w := p.stdin
	p.stdin = nil
	p.pipeFd = 0
	cmd := p.cmd
	p.cmd = nil
	pid := p.pid
	p.pid = 0
	done := p.exitedCh
	p.exitedCh = nil
	p.mu.Unlock()

	if w != nil {
		_ = w.Close()
	}

	if cmd != nil && done != nil {
		select {
		case <-done:
		case <-time.After(150 * time.Millisecond):
			if pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
			select {
			case <-done:
			case <-time.After(100 * time.Millisecond):
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
				<-done
			}
		}
	}
}

func (p *Player) recoverBlockedWrite() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running && !p.writeSince.IsZero() && time.Since(p.writeSince) > 750*time.Millisecond {
		_ = p.cmd.Process.Signal(syscall.SIGINT)
		p.writeSince = time.Now()
	}
}

func (p *Player) IsRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

// PCMRetimer carries fractional timing across UDP packets. Re-anchoring the
// interpolation at every packet changes the phase periodically, even on a
// continuous tone.
type PCMRetimer struct {
	history [3][2]float64
	phase   float64
	rate    float64
	ready   bool
}

func (r *PCMRetimer) sample(pcm []byte, frame, channel int) float64 {
	if frame < 0 {
		return r.history[frame+3][channel]
	}
	return float64(int16(binary.LittleEndian.Uint16(pcm[frame*4+channel*2:])))
}

func (r *PCMRetimer) convert(pcm, out []byte, rate float64, discontinuity bool) []byte {
	frames := len(pcm) / 4
	if frames < 3 {
		return pcm
	}
	if !r.ready || discontinuity {
		*r = PCMRetimer{ready: true, rate: rate}
		first := [2]float64{r.sample(pcm, 0, 0), r.sample(pcm, 0, 1)}
		for i := range r.history {
			r.history[i] = first
		}
	}
	r.rate += .12 * (rate - r.rate)
	step := 1 / (1 + r.rate)
	needed := (int(math.Ceil(float64(frames)/step)) + 1) * 4
	if cap(out) < needed {
		out = make([]byte, needed)
	}
	out = out[:needed]
	written := 0
	for r.phase < float64(frames) {
		i := int(r.phase)
		f := r.phase - float64(i)
		for ch := 0; ch < 2; ch++ {
			a, b := r.sample(pcm, i-3, ch), r.sample(pcm, i-2, ch)
			c, d := r.sample(pcm, i-1, ch), r.sample(pcm, i, ch)
			v := b + .5*f*(c-a+f*(2*a-5*b+4*c-d+f*(3*b-3*c+d-a)))
			v = math.Max(-32768, math.Min(32767, v))
			binary.LittleEndian.PutUint16(out[written+ch*2:], uint16(int16(math.Round(v))))
		}
		written += 4
		r.phase += step
	}
	r.phase -= float64(frames)
	for i := range r.history {
		for ch := range r.history[i] {
			r.history[i][ch] = r.sample(pcm, frames-3+i, ch)
		}
	}
	return out[:written]
}

// applyFade scales stereo S16_LE PCM linearly from startGain to endGain (0.0..1.0).
func applyFade(pcm []byte, startGain, endGain float64) []byte {
	out := make([]byte, len(pcm))
	frames := len(pcm) / 4
	if frames == 0 {
		return out
	}
	for i := 0; i < frames; i++ {
		t := float64(i) / float64(frames)
		g := startGain + (endGain-startGain)*t
		for ch := 0; ch < 2; ch++ {
			off := i*4 + ch*2
			v := float64(int16(binary.LittleEndian.Uint16(pcm[off:off+2]))) * g
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			binary.LittleEndian.PutUint16(out[off:off+2], uint16(int16(math.Round(v))))
		}
	}
	return out
}

// Smooth discontinuities over 2 ms without adding any audio frames.
func bridgePCM(pcm, scratch []byte, previous [2]int32) []byte {
	frames := min(len(pcm)/4, 96)
	if frames < 2 {
		return pcm
	}
	if cap(scratch) < len(pcm) {
		scratch = make([]byte, len(pcm))
	}
	out := scratch[:len(pcm)]
	copy(out, pcm)
	for i := 0; i < frames; i++ {
		for ch := range previous {
			offset := i*4 + ch*2
			sample := int32(int16(binary.LittleEndian.Uint16(pcm[offset:])))
			v := previous[ch] + (sample-previous[ch])*int32(i)/int32(frames-1)
			binary.LittleEndian.PutUint16(out[offset:], uint16(int16(v)))
		}
	}
	return out
}

func lastStereoFrame(pcm []byte) [2]int32 {
	frame := pcm[len(pcm)-4:]
	return [2]int32{int32(int16(binary.LittleEndian.Uint16(frame))), int32(int16(binary.LittleEndian.Uint16(frame[2:])))}
}

type queuedFrame struct {
	seq     uint32
	pcm     []byte
	frameMs float64
	isPLC   bool
}

// Retry a failed clean lock when programme audio becomes measurable. Room
// estimates made while both speakers play do not count as a clean lock.
const (
	burstRecoveryDuration = 2 * time.Second
	// Shorter bursts can drain the queue when TV speakers have low latency.
	burstGapThreshold = 60 * time.Millisecond

	maxAcquireRetries       = 2
	firstAcquireRetryWait   = 4 * time.Second
	secondAcquireRetryWait  = 12 * time.Second
	acquireRetryMinTvVol    = 3
	acquireRetryMinRefRms   = 0.05
	acquireRetryLoudRefRms = 0.08
	acquireRetrySecondRms  = 0.10

	xrunStormThreshold = 3
	xrunStormWindow    = 1500 * time.Millisecond
	xrunStormCooldown  = 5 * time.Second
)

// xrunStormDetector detects ALSA dmix underrun death spirals (>=3 xruns in 1.5s)
// where aplay repeatedly toggles sy6045s SPK OFF/ON instead of recovering cleanly.
type xrunStormDetector struct {
	events        []time.Time
	lastRestartAt time.Time
}

func (d *xrunStormDetector) Reset() {
	d.events = d.events[:0]
}

func (d *xrunStormDetector) Record(now time.Time, delta int) bool {
	if delta <= 0 {
		return false
	}
	cutoff := now.Add(-xrunStormWindow)
	kept := d.events[:0]
	for _, ts := range d.events {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	d.events = kept
	for i := 0; i < delta && len(d.events) < xrunStormThreshold; i++ {
		d.events = append(d.events, now)
	}
	if len(d.events) >= xrunStormThreshold && (d.lastRestartAt.IsZero() || now.Sub(d.lastRestartAt) >= xrunStormCooldown) {
		d.lastRestartAt = now
		d.events = d.events[:0]
		return true
	}
	return false
}

// acquireRetryTracker schedules at most two automatic silent re-acquires when
// startup ACQUIRE failed (e.g. quiet song intro, startup silence, or low TV volume)
// and measurable audio or higher volume subsequently appears.
type acquireRetryTracker struct {
	locked        bool
	retriesUsed   int
	lastEndAt     time.Time
	lastTvVol     int64
	lastMaxRefRms float64
}

func (t *acquireRetryTracker) OnNewSession() {
	t.locked = false
	t.retriesUsed = 0
}

func (t *acquireRetryTracker) OnAcquireComplete(locked bool, now time.Time, tvVol int64, maxRefRms float64) {
	t.locked = locked
	t.lastEndAt = now
	t.lastTvVol = tvVol
	t.lastMaxRefRms = maxRefRms
}

func (t *acquireRetryTracker) ShouldRetry(now time.Time, tvVol int64, curRefRms float64) (string, bool) {
	if t.locked || t.retriesUsed >= maxAcquireRetries || t.lastEndAt.IsZero() {
		return "", false
	}
	if tvVol < acquireRetryMinTvVol || curRefRms < acquireRetryMinRefRms {
		return "", false
	}
	elapsed := now.Sub(t.lastEndAt)
	volRaised := tvVol >= t.lastTvVol+2
	if t.retriesUsed == 0 {
		if elapsed < firstAcquireRetryWait {
			return "", false
		}
		if curRefRms >= acquireRetryLoudRefRms {
			t.retriesUsed++
			return "audio_louder", true
		}
		if volRaised {
			t.retriesUsed++
			return "volume_raised", true
		}
		return "", false
	}
	if elapsed < secondAcquireRetryWait {
		return "", false
	}
	if volRaised {
		t.retriesUsed++
		return "volume_raised", true
	}
	if t.lastMaxRefRms < acquireRetryLoudRefRms && curRefRms >= math.Max(acquireRetrySecondRms, t.lastMaxRefRms*1.8) {
		t.retriesUsed++
		return "audio_much_louder", true
	}
	return "", false
}

func playbackQueueLimit(targetMs float64, hw, recovering bool) int64 {
	headroomMs := 35.0
	if recovering {
		headroomMs = 15
	}
	return int64((targetMs + headroomMs) * 192)
}

// aplayStartupPrefillMs returns how many ms of audio a freshly launched aplay
// drains from the Go queue to fill its ALSA ring buffer before reaching steady state.
// Pre-buffering targetQ + prefillMs before starting aplay ensures the very first
// audible sample lands on-time at dst (0 ms startup lag, no 4-second -20000ppm ramp).
func aplayStartupPrefillMs(hwMode, stockDmix bool, targetDelayMs int) float64 {
	if hwMode {
		return 0
	}
	if stockDmix {
		return 60.0 // --buffer-size=2880 (60 ms)
	}
	if dmixAplayBufferFrames(targetDelayMs) >= 1920 {
		return 40.0 // --buffer-size=1920 (40 ms)
	}
	return 30.0 // --buffer-size=1440 (30 ms)
}

// trimQueueAfterXrun drops stale queued frames down to targetQMs+5 ms right after
// an ALSA underrun so aplay recovery never turns into a multi-second audio lag.
func trimQueueAfterXrun(queue chan queuedFrame, queuedBytes *int64, droppedPkts *uint64, current queuedFrame, pipeBytes int64, targetQMs float64) (queuedFrame, int) {
	maxAfterTrim := int64((targetQMs + 5.0) * 192.0)
	trimmed := 0
	for atomic.LoadInt64(queuedBytes)+pipeBytes > maxAfterTrim {
		select {
		case next := <-queue:
			atomic.AddInt64(queuedBytes, -int64(len(next.pcm)))
			atomic.AddUint64(droppedPkts, 1)
			current = next
			trimmed++
		default:
			return current, trimmed
		}
	}
	return current, trimmed
}

// Physical lower bound for TV speaker acoustic lag after ALSA loopback capture
// (bare VOX speakers in HDMI Game Mode are >= 50 ms; anything below 35 ms is
// periodic/noise false correlation and must never lock ACQUIRE).
const minValidTvLagMs = 35.0

// Agree across independent microphone windows before updating the target.
func confirmTvWindows(current AcousticResult, recent []AcousticResult) (AcousticResult, bool) {
	if current.TvLagMs < minValidTvLagMs || current.TvPsr < 4 || current.Contrast < 1.10 || current.RefRms < 0.004 {
		return AcousticResult{}, false
	}
	for _, prior := range recent {
		if prior.TvLagMs < minValidTvLagMs || prior.TvPsr < 4 || prior.Contrast < 1.10 || prior.RefRms < 0.004 {
			continue
		}
		delta := math.Abs(prior.TvLagMs - current.TvLagMs)
		// At the noisy edge, require both windows to show a pronounced peak.
		// Network bursts move the reference time by a few milliseconds.
		if delta <= 12 && (prior.Valid && current.Valid || prior.TvPsr >= 7 && current.TvPsr >= 7) {
			current.TvLagMs = (prior.TvLagMs + current.TvLagMs) / 2
			current.Valid = true
			return current, true
		}
		if delta <= 8 && (prior.Valid || current.Valid) {
			if prior.Valid && (!current.Valid || prior.TvPsr > current.TvPsr) {
				return prior, true
			}
			return current, true
		}
	}
	return AcousticResult{}, false
}

// confirmLongAcquireWindow accepts a 1200 ms clean-acquire fallback peak on quiet
// playback (where musical harmonics keep contrast around 1.05..1.14) only when
// PSR >= 6.0 and at least one earlier short window agreed within 6 ms.
func confirmLongAcquireWindow(longRes AcousticResult, recent []AcousticResult) bool {
	if !longRes.Valid || longRes.TvLagMs < minValidTvLagMs || longRes.TvPsr < 6.0 || longRes.Contrast < 1.05 {
		return false
	}
	for _, r := range recent {
		if r.TvLagMs >= minValidTvLagMs && r.TvPsr >= 4.5 && math.Abs(r.TvLagMs-longRes.TvLagMs) <= 6.0 {
			return true
		}
	}
	return false
}

// HDMI startup requires three independent windows within the same 8 ms band.
func confirmHDMIWindows(current AcousticResult, recent []AcousticResult) (AcousticResult, bool) {
	if !current.Valid || current.TvLagMs < minValidTvLagMs {
		return AcousticResult{}, false
	}
	for i, first := range recent {
		if !first.Valid || first.TvLagMs < minValidTvLagMs || math.Abs(first.TvLagMs-current.TvLagMs) > 8 {
			continue
		}
		for _, second := range recent[i+1:] {
			if !second.Valid || second.TvLagMs < minValidTvLagMs || math.Abs(second.TvLagMs-current.TvLagMs) > 8 ||
				math.Abs(first.TvLagMs-second.TvLagMs) > 8 {
				continue
			}
			lo := min(current.TvLagMs, first.TvLagMs, second.TvLagMs)
			hi := max(current.TvLagMs, first.TvLagMs, second.TvLagMs)
			current.TvLagMs += first.TvLagMs + second.TvLagMs - lo - hi
			return current, true
		}
	}
	return AcousticResult{}, false
}

func main() {
	port := "12345"
	if len(os.Args) > 1 {
		port = os.Args[1]
	}

	rotLog, err := NewRotatingLog("/tmp/station-rx.log", stationLogMaxBytes)
	if err == nil {
		setLogOutput(rotLog)
		defer rotLog.Close()
	}
	if err := prioritizeDaemon(os.Getpid()); err != nil {
		logf("[daemon-priority] %v\n", err)
	}
	ensureLowLatAsoundMount()

	addr, err := net.ResolveUDPAddr("udp4", "0.0.0.0:"+port)
	if err != nil {
		logf("ResolveUDPAddr error: %v\n", err)
		os.Exit(1)
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		logf("ListenUDP error: %v\n", err)
		os.Exit(1)
	}
	defer conn.Close()
	_ = conn.SetReadBuffer(524288)

	player := &Player{}
	volWorker := NewVolumeWorker()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		volWorker.Stop()
		player.Stop()
		if rotLog != nil {
			_ = rotLog.Close()
		}
		os.Exit(0)
	}()

	closedLoop := isClosedLoopEnabled()
	tvActEnabled := isTvActuatorEnabled()
	initialDelay, delayOnDisk := getInitialDelayMs()
	delayPersister := newDelayStore("/data/audiosync/delay_ms", initialDelay, delayOnDisk)
	saveCalibratedDelay := func(delayMs int) {
		delayPersister.SaveIfChanged(delayMs)
	}
	initialBassStrength := readBassBoostStrength()
	var bassBoostBits atomic.Uint64
	bassBoostBits.Store(math.Float64bits(initialBassStrength))
	stockDmix := isStockDmixActive()
	ctrl := NewSyncController(initialDelay, closedLoop, tvActEnabled)
	ctrl.SetStockDmixMode(stockDmix)
	acoustic := NewAcousticEstimator()
	acoustic.StartPassiveDmaReader()

	disableWifiPowerSave("wlan0")

	dmixLabel := "1920/480"
	if stockDmix {
		dmixLabel = "stock-7680/960(aplay-2880/960)"
	}
	logf("[station-rx] v3.2 burst recovery started on UDP4 %s | closed_loop=%t tv_actuator=%t init_delay=%d ms bass_boost=%.2f (dmix=%s, hw:0,0 H_min=%.0f/Q_min=%.0f ms)\n",
		addr.String(), closedLoop, tvActEnabled, initialDelay, initialBassStrength, dmixLabel, hwAlsaBaseMs, hwMinQMs)

	// Poll /data/audiosync/bass_boost once per second for click-free live A/B toggling
	go func() {
		last := initialBassStrength
		ticker := time.NewTicker(1 * time.Second)
		for range ticker.C {
			next := readBassBoostStrength()
			if next != last {
				last = next
				bassBoostBits.Store(math.Float64bits(next))
				logf("[bass-dsp] strength=%.2f\n", next)
			}
		}
	}()

	var (
		rxPkts              uint64
		droppedPkts         uint64
		appStarvation       uint64
		hwConcealment       uint64
		plcFrames           uint64
		silenceRelease      uint64
		resyncEvents        uint64
		queuedBytes         int64
		lastPacketNano      int64
		atomicIsMuted       int64
		atomicTvVol         int64 = 5
		atomicStationVolPct int64 = 33
		playbackEpoch       uint64
		acquireActive       int32 // 1 while in ACQUIRE/probe (playback paused silently)
		prefillActive       int32 // 1 while draining startup prefill into a freshly opened aplay
		alicePaused         int32 // 1 while Alice LED ring is active in hw:0,0 mode (yields speaker to Alice)
		muteFadeReq         int32 // 1 to trigger immediate 20 ms fade-out & stop
		maxPacketGapNs      atomic.Int64
		burstRecoveryUntil  atomic.Int64
		trackQueueBits      atomic.Uint64
		syn3Stream          atomic.Bool
		atomicLowLatFlag    int32 // 1 when SYN3 FLAG_LOW_LATENCY is set
	)

	queue := make(chan queuedFrame, 400)
	enqueue := func(f queuedFrame, recovering bool) {
		prefillMs := 0.0
		if !player.IsRunning() || atomic.LoadInt32(&prefillActive) != 0 {
			prefillMs = aplayStartupPrefillMs(ctrl.IsLowLatencyHwMode(), stockDmix, ctrl.TargetDelayMs())
		}
		maxBytes := playbackQueueLimit(ctrl.TargetQueueMs()+prefillMs, ctrl.IsLowLatencyHwMode(), recovering)
		inFlight := int64(len(f.pcm))
		if recovering {
			inFlight += int64(player.PipeQueuedBytes())
		}
		for atomic.LoadInt64(&queuedBytes)+inFlight > maxBytes {
			select {
			case old := <-queue:
				atomic.AddInt64(&queuedBytes, -int64(len(old.pcm)))
				atomic.AddUint64(&droppedPkts, 1)
			default:
				goto pushNow
			}
		}
	pushNow:
		select {
		case queue <- f:
			atomic.AddInt64(&queuedBytes, int64(len(f.pcm)))
		default:
			atomic.AddUint64(&droppedPkts, 1)
		}
	}
	drainQueue := func() {
		for {
			select {
			case old := <-queue:
				atomic.AddInt64(&queuedBytes, -int64(len(old.pcm)))
			default:
				return
			}
		}
	}

	var tvAddrMu sync.Mutex
	var lastTvAddr *net.UDPAddr
	configuredPeer := getConfiguredPeerIP()

	sendTelemetry := func(cmdSeq uint8) {
		tvAddrMu.Lock()
		dst := lastTvAddr
		tvAddrMu.Unlock()
		if dst == nil {
			return
		}
		qMs := float64(atomic.LoadInt64(&queuedBytes)+int64(player.PipeQueuedBytes())) / 192.0
		snap := ctrl.Snapshot(qMs, time.Now())

		var flags uint8
		if snap.ClosedLoop {
			flags |= sak2FlagClosedLoop
		}
		if snap.LastValidAgeMs >= 0 && snap.LastValidAgeMs < 15000 {
			flags |= sak2FlagValid
		}
		if snap.CacheUsed {
			flags |= sak2FlagCacheUsed
		}

		sak2 := EncodeSak2(Sak2Packet{
			State:          snap.State,
			Flags:          flags,
			ReqTvDelayMs:   uint16(snap.ReqDtvMs),
			StationDelayMs: uint16(snap.DstMs),
			LtvTenths:      uint16(math.Max(0, math.Round(snap.LtvMs*10))),
			ErrTenths:      int16(math.Round(snap.ErrMs * 10)),
			ConfPermille:   uint16(math.Round(snap.Conf * 1000)),
			CmdSeq:         cmdSeq,
		})
		_, _ = conn.WriteToUDP(sak2[:], dst)

		// Send legacy SACK only to Android v2 / legacy SYNC clients (avoid duplicate acks for SYN3)
		if !syn3Stream.Load() {
			legacy := EncodeLegacySack(
				uint16(snap.ReqDtvMs),
				uint16(snap.DstMs),
				int16(math.Round(snap.ErrMs*10)),
				uint16(math.Round(snap.Conf*1000)),
			)
			_, _ = conn.WriteToUDP(legacy[:], dst)
		}
	}

	// Trigger silent ACQUIRE sequence (keeps speaker silent 0.4..2.0s to measure clean L_tv)
	acquireTrigger := make(chan string, 4)
	triggerAcquire := func(reason string) {
		select {
		case acquireTrigger <- reason:
		default:
		}
	}

	// 1. Standby, Watchdog & Alice LED Yield Goroutine
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		var aliceLed aliceLedTracker
		for range ticker.C {
			player.recoverBlockedWrite()
			now := time.Now()
			prevAlice := atomic.LoadInt32(&alicePaused) != 0
			nextAlice := aliceLed.Update(now, readAliceLedActive(), player.IsHwMode() || prevAlice)
			if nextAlice != prevAlice {
				if nextAlice {
					atomic.StoreInt32(&alicePaused, 1)
					logf("[alice-yield] Alice LED active in hw:0,0 mode -> pausing TV audio so Alice can listen & reply\n")
				} else {
					atomic.StoreInt32(&alicePaused, 0)
					logf("[alice-yield] Alice finished -> resuming TV audio sync\n")
				}
			}
			last := atomic.LoadInt64(&lastPacketNano)
			if last == 0 {
				continue
			}
			gapMs := (time.Now().UnixNano() - last) / int64(time.Millisecond)
			if gapMs > 1500 && (player.IsRunning() || ctrl.State() != StateIdle) {
				logf("[station-rx] Standby/silence (%d ms without packets) -> releasing ALSA for Alice.\n", gapMs)
				atomic.StoreInt32(&acquireActive, 0)
				player.Stop()
				drainQueue()
				ctrl.EnterIdle("standby_timeout")
				atomic.AddUint64(&silenceRelease, 1)
			}
		}
	}()

	// 2. ACQUIRE + TRACK Acoustic Controller Goroutine (also handles cmd_probe & cmd_step)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		var trackEpoch uint64
		var lastHandledBurst int64
		var lastTrackLogAt time.Time
		var lastTrackStatus string
		var retryTracker acquireRetryTracker
		for {
			select {
			case reason := <-acquireTrigger:
				if atomic.LoadInt64(&atomicIsMuted) != 0 {
					atomic.StoreInt32(&acquireActive, 0)
					continue
				}
				if reason != "acquire_retry" {
					retryTracker.OnNewSession()
				}
				started := time.Now()
				atomic.StoreInt32(&acquireActive, 1)
				player.Stop()
				drainQueue()
				ctrl.EnterAcquire(reason)
				acquireEpoch := atomic.LoadUint64(&playbackEpoch)
				sendTelemetry(0)
				logf("[acquire] Started silent capture (%s)\n", reason)

				acoustic.ResetAccumulator()
				probeWindows := []int{420, 500, 480}
				deadline := started.Add(1780 * time.Millisecond)
				confirm := confirmTvWindows
				hdmi := atomic.LoadInt32(&atomicLowLatFlag) != 0
				if hdmi {
					probeWindows = []int{750, 850, 950}
					deadline = started.Add(5250 * time.Millisecond)
					confirm = confirmHDMIWindows
				}
				var recent [4]AcousticResult
				sampleCount := 0
				maxRefRms := 0.0
				// Leave room for the first packets to align with the microphone ring.
				time.Sleep(time.Duration(probeWindows[0]+170) * time.Millisecond)
				joined := false
				for time.Until(deadline) > 100*time.Millisecond {
					if atomic.LoadInt64(&atomicIsMuted) != 0 {
						break
					}
					last := atomic.LoadInt64(&lastPacketNano)
					if last > 0 && (time.Now().UnixNano()-last) > int64(1200*time.Millisecond) {
						break
					}
					capturedAt := time.Now()
					burstAtCapture := burstRecoveryUntil.Load()
					res := acoustic.AnalyzeCleanTvLag(probeWindows[sampleCount%len(probeWindows)], false, 5.0, 1.15)
					if res.RefRms > maxRefRms {
						maxRefRms = res.RefRms
					}
					if hdmi && (capturedAt.UnixNano() < burstAtCapture || burstRecoveryUntil.Load() != burstAtCapture) {
						res = AcousticResult{Status: "BURST_RECOVERY"}
					}
					if acquireEpoch != atomic.LoadUint64(&playbackEpoch) {
						break
					}
					logf("[acquire-check] ltv=%.2f psr=%.2f contrast=%.2f rms_ref=%.4f rms_mic=%.5f status=%s\n", res.TvLagMs, res.TvPsr, res.Contrast, res.RefRms, res.MicRms, res.Status)
					candidate, ready := confirm(res, recent[:])
					recent[sampleCount%len(recent)] = res
					sampleCount++
					if !ready {
						next := time.Duration(probeWindows[sampleCount%len(probeWindows)]) * time.Millisecond
						// The microphone keeps collecting during analysis. Count
						// that time toward the next independent window.
						nextAt := capturedAt.Add(next)
						if !nextAt.Add(100 * time.Millisecond).Before(deadline) {
							break
						}
						time.Sleep(time.Until(nextAt))
						continue
					}
					res = candidate
					logf("[acquire-confirmed] independent TV peak %.2f ms\n", res.TvLagMs)
					if ok, newDst, _, cmdSeq := ctrl.HandleAcquireResult(res, time.Now()); ok {
						if !ctrl.IsLowLatencyHwMode() {
							saveCalibratedDelay(newDst)
						}
						sendTelemetry(cmdSeq)
						joined = true
						break
					}
					time.Sleep(250 * time.Millisecond)
				}
				if !joined && !hdmi && acquireEpoch == atomic.LoadUint64(&playbackEpoch) && atomic.LoadInt64(&atomicIsMuted) == 0 {
					// Quiet playback (e.g. TV=4 at night) may miss short 420-500 ms windows with LOW_PSR.
					// Reuse the ~1200 ms of already-captured clean silent audio before giving up (zero extra wait).
					// Lower contrast (1.05) is safe when PSR >= 6.0 AND an earlier independent short window agreed within 6 ms.
					res := acoustic.AnalyzeCleanTvLag(1200, false, 6.0, 1.05)
					if res.RefRms > maxRefRms {
						maxRefRms = res.RefRms
					}
					logf("[acquire-long] ltv=%.2f psr=%.2f contrast=%.2f rms_ref=%.4f rms_mic=%.5f status=%s\n",
						res.TvLagMs, res.TvPsr, res.Contrast, res.RefRms, res.MicRms, res.Status)
					if confirmLongAcquireWindow(res, recent[:min(sampleCount, len(recent))]) {
						if ok, newDst, _, cmdSeq := ctrl.HandleAcquireResult(res, time.Now()); ok {
							if !ctrl.IsLowLatencyHwMode() {
								saveCalibratedDelay(newDst)
							}
							sendTelemetry(cmdSeq)
							joined = true
						}
					}
				}
				if !joined && atomic.LoadInt64(&atomicIsMuted) == 0 && (acquireEpoch == atomic.LoadUint64(&playbackEpoch) || len(acquireTrigger) == 0) {
					newDst, _, cmdSeq := ctrl.HandleAcquireTimeout(time.Now())
					if !ctrl.IsLowLatencyHwMode() {
						saveCalibratedDelay(newDst)
					}
					sendTelemetry(cmdSeq)
				}
				if atomic.LoadInt64(&atomicIsMuted) == 0 && acquireEpoch == atomic.LoadUint64(&playbackEpoch) {
					retryTracker.OnAcquireComplete(joined, time.Now(), atomic.LoadInt64(&atomicTvVol), maxRefRms)
				}
				drainQueue()
				atomic.StoreInt32(&acquireActive, 0)
				logf("[acquire] Complete -> JOIN (dst=%d ms, hw=%t, state=%s, locked=%t, elapsed_ms=%d)\n",
					ctrl.TargetDelayMs(), ctrl.IsLowLatencyHwMode(), ctrl.State(), joined, time.Since(started).Milliseconds())

			case <-ticker.C:
				// Check manual diagnostic probe trigger: /data/audiosync/cmd_probe
				if data, err := os.ReadFile("/data/audiosync/cmd_probe"); err == nil {
					_ = os.Remove("/data/audiosync/cmd_probe")
					durMs := 2000
					if v, e := strconv.Atoi(strings.TrimSpace(string(data))); e == nil && v >= 500 && v <= 5000 {
						durMs = v
					}
					atomic.StoreInt32(&acquireActive, 1)
					player.Stop()
					acoustic.ResetAccumulator()
					time.Sleep(time.Duration(durMs) * time.Millisecond)
					res := acoustic.AnalyzeCleanTvLag(min(durMs, 1500), false, 5.0, 1.10)
					logf("[probe] ltv=%.2f psr=%.2f contrast=%.2f peak_idx=%d rms_ref=%.5f rms_mic=%.5f status=%s\n",
						res.TvLagMs, res.TvPsr, res.Contrast, res.PeakIdx, res.RefRms, res.MicRms, res.Status)
					atomic.StoreInt32(&acquireActive, 0)
					continue
				}

				// Check manual step trigger: /data/audiosync/cmd_step
				if data, err := os.ReadFile("/data/audiosync/cmd_step"); err == nil {
					_ = os.Remove("/data/audiosync/cmd_step")
					if step, e := strconv.Atoi(strings.TrimSpace(string(data))); e == nil {
						oldD := ctrl.TargetDelayMs()
						ctrl.SetStationDelayManual(oldD + step)
						saveCalibratedDelay(ctrl.TargetDelayMs())
						logf("[diag-cmd] MANUAL STEP: %+d ms (%d -> %d ms)\n", step, oldD, ctrl.TargetDelayMs())
					}
				}

				ctrl.SetClosedLoop(isClosedLoopEnabled())
				ctrl.SetTvActuatorEnabled(isTvActuatorEnabled())

				if !player.IsRunning() || atomic.LoadInt32(&acquireActive) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 || atomic.LoadInt64(&atomicTvVol) < 1 {
					continue
				}

				burst := burstRecoveryUntil.Load()
				if time.Now().UnixNano() < burst {
					if burst != lastHandledBurst {
						acoustic.ResetAccumulator()
						ctrl.ResetLiveTracking()
						lastHandledBurst = burst
					}
					continue
				}
				epoch := atomic.LoadUint64(&playbackEpoch)
				if trackEpoch != epoch {
					trackEpoch = epoch
					acoustic.ResetAccumulator()
					ctrl.ResetLiveTracking()
				}
				queueMs := math.Float64frombits(trackQueueBits.Load())
				trackWindowMs := 1000
				targetMs := ctrl.TargetDelayMs()
				if ctrl.IsLowLatencyHwMode() && targetMs < 200 {
					trackWindowMs = 480
				}
				hdmi := atomic.LoadInt32(&atomicLowLatFlag) != 0
				// During active playback, use clean digital loopback (TODDR_B) only.
				// Mixed-mic correlation cannot reliably separate TV speakers from Station's
				// own room reflections (~10..17 ms after SpkLag); clean silent ACQUIRE sets dst.
				res := acoustic.AnalyzeTrackLoopbackOnly(trackWindowMs, float64(targetMs))
				if epoch != atomic.LoadUint64(&playbackEpoch) || !player.IsRunning() || burstRecoveryUntil.Load() != burst {
					continue
				}
				now := time.Now()
				if syn3Stream.Load() && now.UnixNano()-atomic.LoadInt64(&lastPacketNano) >= int64(burstGapThreshold) {
					ctrl.ResetLiveTracking()
					continue
				}
				if retryReason, ok := retryTracker.ShouldRetry(now, atomic.LoadInt64(&atomicTvVol), res.RefRms); ok {
					logf("[acquire-retry] %s (cur_rms=%.4f prev_rms=%.4f tv_vol=%d retry=%d/%d)\n",
						retryReason, res.RefRms, retryTracker.lastMaxRefRms, atomic.LoadInt64(&atomicTvVol),
						retryTracker.retriesUsed, maxAcquireRetries)
					atomic.StoreInt32(&acquireActive, 1)
					triggerAcquire("acquire_retry")
					continue
				}
				if h, changed := ctrl.CalibrateHardwareDelay(res, queueMs, now); changed {
					logf("[acoustic-sync] loopback calibration H=%.1f ms targetQ=%.1f ms\n",
						h, ctrl.TargetQueueMs())
				}
				newDst, _ := ctrl.HandleLiveTrackResult(res, now, hdmi)
				if res.SpkConf >= 0.55 {
					if res.Status != lastTrackStatus || now.Sub(lastTrackLogAt) >= 5*time.Second {
						lastTrackLogAt = now
						lastTrackStatus = res.Status
						logf("[track] epoch=%d hw=%t spk=%.1f status=%s dst=%d\n",
							atomic.LoadUint64(&playbackEpoch), ctrl.IsLowLatencyHwMode(), res.SpkLagMs, res.Status, newDst)
					}
				}
				sendTelemetry(0)
			}
		}
	}()

	// 3. Periodic SAK2 / SACK Telemetry Keepalive (every 500 ms)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		for range ticker.C {
			if player.IsRunning() || atomic.LoadInt32(&acquireActive) != 0 {
				sendTelemetry(0)
			}
		}
	}()

	// 4. UDP Receiver Goroutine (SYN3 + legacy SYNC + TVAP + Peer IP validation + ReorderBuffer)
	reorder := NewReorderBuffer(3)
	go func() {
		buf := make([]byte, 4096)
		var peerIP string = configuredPeer
		var lastPeerTime time.Time

		for {
			n, srcAddr, err := conn.ReadFromUDP(buf)
			if err != nil || n < 4 || srcAddr == nil {
				continue
			}

			// Peer IP validation: only accept packets from paired TV IP (resets after 15s idle if unconfigured)
			srcIP := srcAddr.IP.String()
			if configuredPeer != "" && srcIP != configuredPeer {
				continue
			}
			if configuredPeer == "" {
				if peerIP == "" || time.Since(lastPeerTime) > 15*time.Second {
					peerIP = srcIP
				} else if srcIP != peerIP {
					continue
				}
			}
			lastPeerTime = time.Now()

			// Check TVAP control packet
			if tvap, ok := ParseTvapPacket(buf[:n]); ok {
				ctrl.HandleTvap(tvap)
				logf("[tvap] applied=%d ms status=%d seq=%d\n", tvap.AppliedTvDelayMs, tvap.Status, tvap.CmdSeq)
				continue
			}

			pkt, ok := ParseAudioPacket(buf[:n])
			if !ok {
				continue
			}

			nowNano := time.Now().UnixNano()
			prevLast := atomic.LoadInt64(&lastPacketNano)
			idleNow := prevLast == 0 || (nowNano-prevLast) > int64(1500*time.Millisecond)
			if !idleNow && reorder.IsDuplicate(pkt) {
				reorder.Push(pkt)
				continue
			}

			syn3Stream.Store(pkt.ProtoVer == 3)
			tvAddrMu.Lock()
			lastTvAddr = srcAddr
			tvAddrMu.Unlock()

			prevNano := atomic.SwapInt64(&lastPacketNano, nowNano)
			gap := nowNano - prevNano
			wasIdle := prevNano == 0 || gap > int64(1500*time.Millisecond)
			if !wasIdle && gap > maxPacketGapNs.Load() {
				maxPacketGapNs.Store(gap)
			}
			atomic.AddUint64(&rxPkts, 1)

			// Update volume via serialized worker (and atomic pct for hw:0,0 software volume)
			atomic.StoreInt64(&atomicTvVol, int64(pkt.TvVol))
			mutedOrZero := pkt.IsMuted || pkt.StationVolPct <= 0
			volPct := pkt.StationVolPct
			if mutedOrZero {
				volPct = 0
			}
			atomic.StoreInt64(&atomicStationVolPct, int64(volPct))
			volWorker.Set(pkt.TvVol, pkt.StationVolPct, pkt.IsMuted)

			// Instant Mute / 0% volume handling: fade out and stop aplay without zeroing ALSA Master
			if mutedOrZero {
				if atomic.SwapInt64(&atomicIsMuted, 1) == 0 {
					atomic.StoreInt32(&muteFadeReq, 1)
					logf("[station-rx] Instant Mute/0%% volume received -> fade-out & pause (ALSA Master preserved)\n")
				}
				continue
			} else {
				if atomic.SwapInt64(&atomicIsMuted, 0) != 0 {
					wasIdle = true
				}
			}

			lowLatVal := int32(0)
			if pkt.LowLatency {
				lowLatVal = 1
			}
			prevLowLat := atomic.SwapInt32(&atomicLowLatFlag, lowLatVal)
			lowLatChanged := !wasIdle && (prevLowLat != lowLatVal)

			startAcquire := wasIdle || (pkt.SessionReset && atomic.LoadInt32(&acquireActive) == 0)
			if startAcquire {
				reorder.Reset()
				atomic.StoreInt32(&acquireActive, 1)
				ctrl.SetLowLatencyHwMode(pkt.LowLatency)
				atomic.AddUint64(&playbackEpoch, 1)
				reason := "stream_start"
				if !wasIdle {
					reason = "audio_onset"
				}
				triggerAcquire(reason)
			}

			if wasIdle || pkt.SessionReset || lowLatChanged {
				burstRecoveryUntil.Store(0)
			} else if pkt.ProtoVer == 3 && gap >= int64(burstGapThreshold) {
				burstRecoveryUntil.Store(nowNano + int64(burstRecoveryDuration))
				logf("[burst-recovery] seq=%d receive_gap_ms=%.1f\n", pkt.Seq, float64(gap)/float64(time.Millisecond))
			}
			ready, majorReset := reorder.Push(pkt)
			if (majorReset || lowLatChanged) && !startAcquire {
				atomic.AddUint64(&resyncEvents, 1)
				atomic.AddUint64(&playbackEpoch, 1)
				// A source marker during an active stream resets DSP tracking.
				// Keep feeding the current playback route until the stream goes idle.
			}

			for _, rp := range ready {
				if rp.IsPLC {
					atomic.AddUint64(&plcFrames, 1)
				}
				// Feed monotonic reference ring (PLC frames marked so correlator ignores them)
				acoustic.FeedUdpReferenceChunk48k(rp.PCM, rp.IsPLC)

				// Only enqueue for playback when not in silent ACQUIRE
				if atomic.LoadInt32(&acquireActive) == 0 {
					recovering := nowNano < burstRecoveryUntil.Load()
					if !recovering || !rp.IsPLC {
						enqueue(queuedFrame{seq: rp.Seq, pcm: rp.PCM, frameMs: rp.FrameMs, isPLC: rp.IsPLC}, recovering)
					}
				}
			}
		}
	}()

	// 5. Honest Atomic Telemetry Logger (every 5s active; throttled to 60s in steady IDLE)
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		var lastIdleLogAt time.Time
		var lastTelState SyncState = 255
		var lastTelRx uint64
		for range ticker.C {
			rx := atomic.LoadUint64(&rxPkts)
			if rx == 0 {
				continue
			}
			now := time.Now()
			qMs := float64(atomic.LoadInt64(&queuedBytes)+int64(player.PipeQueuedBytes())) / 192.0
			snap := ctrl.Snapshot(qMs, now)
			if snap.State == StateIdle && rx == lastTelRx && lastTelState == StateIdle && now.Sub(lastIdleLogAt) < 60*time.Second {
				continue
			}
			lastTelState = snap.State
			lastTelRx = rx
			if snap.State == StateIdle {
				lastIdleLogAt = now
			}
			var validRate float64
			if snap.TotalChecks > 0 {
				validRate = float64(snap.ValidCount) / float64(snap.TotalChecks)
			}
			logf("[tel] state=%s cl=%t hw=%t ltv=%.1f lst=%.1f err=%+.1f conf=%.2f age_ms=%d vrate=%.2f dst=%d dtv=%d q_ms=%.1f drift=%.0fppm max_rx_gap_ms=%.1f | rx=%d drop=%d xrun=%d starv=%d plc=%d loss=%d reord=%d dup=%d rel=%d hw_fill=%d reason=%s\n",
				snap.State, snap.ClosedLoop, snap.HwMode, snap.LtvMs, snap.LstMs, snap.ErrMs, snap.Conf, snap.LastValidAgeMs,
				validRate, snap.DstMs, snap.DtvMs, snap.QMs, snap.DriftPpm, float64(maxPacketGapNs.Swap(0))/float64(time.Millisecond),
				rx, atomic.LoadUint64(&droppedPkts), player.AlsaXruns(), atomic.LoadUint64(&appStarvation),
				atomic.LoadUint64(&plcFrames), reorder.LossCount.Load(), reorder.ReorderCnt.Load(), reorder.DupCount.Load(), atomic.LoadUint64(&silenceRelease),
				atomic.LoadUint64(&hwConcealment), snap.Reason)
		}
	}()

	// 6. Main Playback Loop with Seamless Fade-In JOIN, Instant Mute Fade-Out, and Separated PLL / Delay Slew
	silence10ms := make([]byte, 1920) // 10 ms stereo S16_LE (one dmix period)
	retimeBuf := make([]byte, 4096)
	bassBuf := make([]byte, 4096)
	softVolBuf := make([]byte, 4096)
	bassDSP := NewBassEnhancer()
	var softVol SoftVolume
	var xrunStorm xrunStormDetector

	for {
		// Wait while idle, muted, Alice active (in hw:0,0), or in silent ACQUIRE
		if atomic.LoadInt32(&acquireActive) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 || atomic.LoadInt32(&alicePaused) != 0 {
			if player.IsRunning() {
				player.Stop()
			}
			if atomic.LoadInt32(&alicePaused) != 0 {
				drainQueue()
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}

		minPrimeMs := ctrl.MinQueueMs()
		targetQMs := ctrl.TargetQueueMs()
		prefillMs := aplayStartupPrefillMs(ctrl.IsLowLatencyHwMode(), stockDmix, ctrl.TargetDelayMs())
		primeBytes := int64((math.Max(minPrimeMs, targetQMs) + prefillMs) * 192.0) // 192 bytes/ms @ 48kHz stereo S16_LE

		for atomic.LoadInt64(&queuedBytes) < primeBytes {
			if atomic.LoadInt32(&acquireActive) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 || atomic.LoadInt32(&alicePaused) != 0 {
				break
			}
			time.Sleep(3 * time.Millisecond)
			minPrimeMs = ctrl.MinQueueMs()
			targetQMs = ctrl.TargetQueueMs()
			prefillMs = aplayStartupPrefillMs(ctrl.IsLowLatencyHwMode(), stockDmix, ctrl.TargetDelayMs())
			primeBytes = int64((math.Max(minPrimeMs, targetQMs) + prefillMs) * 192.0)
		}
		if atomic.LoadInt32(&acquireActive) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 || atomic.LoadInt32(&alicePaused) != 0 {
			continue
		}

		// Discard stale frames above target primeBytes so we JOIN on-time
		for atomic.LoadInt64(&queuedBytes) > primeBytes+1920 {
			select {
			case old := <-queue:
				atomic.AddInt64(&queuedBytes, -int64(len(old.pcm)))
				atomic.AddUint64(&droppedPkts, 1)
			default:
				goto startAplay
			}
		}

	startAplay:
		last := atomic.LoadInt64(&lastPacketNano)
		if last == 0 || (time.Now().UnixNano()-last) > int64(1500*time.Millisecond) {
			drainQueue()
			continue
		}

		controllerHw := ctrl.IsLowLatencyHwMode()
		wantHw := controllerHw && (isExclusiveHwAllowed() || stockDmix)
		atomic.StoreInt32(&prefillActive, 1)
		actualHw, err := player.StartWithFallback(wantHw, ctrl.TargetDelayMs(), stockDmix)
		if err != nil {
			atomic.StoreInt32(&prefillActive, 0)
			logf("[station-rx] aplay start failed: %v\n", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if atomic.LoadInt32(&acquireActive) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 || !player.IsRunning() {
			atomic.StoreInt32(&prefillActive, 0)
			player.Stop()
			continue
		}
		if actualHw != controllerHw {
			ctrl.SetLowLatencyHwMode(actualHw)
		}
		// Trim any frames that arrived during the 40 ms startup check so we JOIN right at targetQ + prefill
		actualPrefillMs := aplayStartupPrefillMs(actualHw, stockDmix, ctrl.TargetDelayMs())
		joinPrimeBytes := int64((math.Max(ctrl.MinQueueMs(), ctrl.TargetQueueMs()) + actualPrefillMs) * 192.0)
		for atomic.LoadInt64(&queuedBytes) > joinPrimeBytes+960 {
			select {
			case old := <-queue:
				atomic.AddInt64(&queuedBytes, -int64(len(old.pcm)))
			default:
				goto joinReady
			}
		}
	joinReady:
		initVolPct := int(atomic.LoadInt64(&atomicStationVolPct))
		bassDSP.ResetForVolume(math.Float64frombits(bassBoostBits.Load()), initVolPct)
		softVol.Reset(initVolPct)
		ctrl.ResetDriftPI()
		ctrl.MarkJoined()
		logf("[station-rx] aplay started (hw=%t) state=%s dst=%d ms targetQ=%.1f ms prefill=%.0f ms\n",
			actualHw, ctrl.State(), ctrl.TargetDelayMs(), ctrl.TargetQueueMs(), actualPrefillMs)

		emaQMs := ctrl.TargetQueueMs()
		windowQueueMs := emaQMs
		trackQueueBits.Store(math.Float64bits(windowQueueMs))
		lastPiTime := time.Now()
		fadeInMsLeft := 40.0 // 40 ms linear fade-in on JOIN
		startupFrames := 0
		prefillFrames := int(math.Round(actualPrefillMs / 5.0))
		if prefillFrames <= 0 {
			atomic.StoreInt32(&prefillActive, 0)
		}
		steadyWait := 25 * time.Millisecond
		if syn3Stream.Load() {
			steadyWait = 20 * time.Millisecond
		}
		if actualHw {
			steadyWait = hwPeriodMs * time.Millisecond
		}
		wait := steadyWait
		timer := time.NewTimer(wait)
		var retimer PCMRetimer
		var previous [2]int32
		var previousSeq uint32
		var hasPrevious, previousGap bool
		lastXruns := player.AlsaXruns()
		xrunStorm.Reset()
		bridgeBuf := make([]byte, 4096)

		for player.IsRunning() {
			if atomic.LoadInt32(&acquireActive) != 0 {
				player.Stop()
				break
			}
			if atomic.LoadInt32(&alicePaused) != 0 {
				select {
				case f := <-queue:
					atomic.AddInt64(&queuedBytes, -int64(len(f.pcm)))
					out := applyFade(f.pcm, 1.0, 0.0)
					if player.IsHwMode() {
						out = softVol.ScalePCM(out, softVolBuf, int(atomic.LoadInt64(&atomicStationVolPct)))
					}
					_ = player.Write(out)
				default:
				}
				player.Stop()
				drainQueue()
				break
			}
			if atomic.SwapInt32(&muteFadeReq, 0) != 0 || atomic.LoadInt64(&atomicIsMuted) != 0 {
				// Fast 20 ms fade-out on next available chunk or silence, then stop ALSA immediately
				select {
				case f := <-queue:
					atomic.AddInt64(&queuedBytes, -int64(len(f.pcm)))
					out := applyFade(f.pcm, 1.0, 0.0)
					if player.IsHwMode() {
						out = softVol.ScalePCM(out, softVolBuf, int(atomic.LoadInt64(&atomicStationVolPct)))
					}
					_ = player.Write(out)
				default:
				}
				player.Stop()
				drainQueue()
				ctrl.EnterIdle("instant_mute")
				break
			}

			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)

			select {
			case f := <-queue:
				wait = steadyWait
				atomic.AddInt64(&queuedBytes, -int64(len(f.pcm)))
				targetQMs = ctrl.TargetQueueMs()
				xruns := player.AlsaXruns()
				xrunDelta := int(xruns - lastXruns)
				xrunOccurred := xrunDelta > 0
				lastXruns = xruns
				if xrunOccurred && xrunStorm.Record(time.Now(), xrunDelta) {
					logf("[xrun-storm] >=%d underruns within %.1fs -> cleanly restarting aplay\n",
						xrunStormThreshold, xrunStormWindow.Seconds())
					player.Stop()
					break
				}
				pipeBytes := int64(player.PipeQueuedBytes())
				startupFrames++
				// After aplay finishes draining prefillFrames into its ALSA buffer and opening ALSA,
				// trim any startup arrival overshoot right back to targetQMs once.
				if startupFrames == prefillFrames+8 {
					var trimmed int
					f, trimmed = trimQueueAfterXrun(queue, &queuedBytes, &droppedPkts, f, pipeBytes, targetQMs)
					if trimmed > 0 {
						curAfter := float64(atomic.LoadInt64(&queuedBytes)+pipeBytes) / 192.0
						emaQMs = curAfter
						logf("[join-trim] dropped=%d q_ms=%.1f target=%.1f\n", trimmed, curAfter, targetQMs)
					}
				}
				if xrunOccurred {
					var trimmed int
					f, trimmed = trimQueueAfterXrun(queue, &queuedBytes, &droppedPkts, f, pipeBytes, targetQMs)
					if trimmed > 0 {
						curAfter := float64(atomic.LoadInt64(&queuedBytes)+pipeBytes) / 192.0
						emaQMs = curAfter
						logf("[xrun-trim] dropped=%d q_ms=%.1f target=%.1f\n", trimmed, curAfter, targetQMs)
					}
				}
				curQMs := float64(atomic.LoadInt64(&queuedBytes)+pipeBytes) / 192.0
				now := time.Now()
				rate := 0.0
				if startupFrames <= prefillFrames {
					// Initial burst filling aplay's ALSA ring buffer: keep 1.0x rate and freeze PI.
					lastPiTime = now
					if startupFrames == prefillFrames {
						atomic.StoreInt32(&prefillActive, 0)
					}
				} else {
					if startupFrames == prefillFrames+1 {
						emaQMs = curQMs
					} else {
						emaQMs = 0.04*curQMs + 0.96*emaQMs
					}
					errQMs := emaQMs - targetQMs
					dt := now.Sub(lastPiTime).Seconds()
					driftPpm := ctrl.UpdateClockDriftPI(errQMs, dt, syn3Stream.Load())
					windowQueueMs += math.Min(1, dt/0.65) * (curQMs - windowQueueMs)
					trackQueueBits.Store(math.Float64bits(windowQueueMs))
					lastPiTime = now

					// Keep the sampling phase continuous while the queue servo changes its rate.
					rate = -driftPpm * 1e-6
					if math.Abs(errQMs) > 3 {
						rate -= math.Max(-0.015, math.Min(0.015, errQMs*0.0008))
					}
				}
				discontinuity := hasPrevious && (f.seq != previousSeq+1 || previousGap != f.isPLC)
				out := retimer.convert(f.pcm, retimeBuf, rate, discontinuity)

				if fadeInMsLeft > 0 {
					startG := (40.0 - fadeInMsLeft) / 40.0
					fadeInMsLeft -= f.frameMs
					if fadeInMsLeft < 0 {
						fadeInMsLeft = 0
					}
					endG := (40.0 - fadeInMsLeft) / 40.0
					out = applyFade(out, startG, endG)
				}

				// Psychoacoustic bass enhancement with automatic high-volume driver protection
				// (rolls off bass boost 65%->95% and engages 90 Hz excursion HPF + -2.5 dB headroom 75%->100%)
				out = bassDSP.ProcessPCMForVolume(out, bassBuf, math.Float64frombits(bassBoostBits.Load()), int(atomic.LoadInt64(&atomicStationVolPct)))

				// In direct hw:0,0 mode, ALSA softvol is bypassed -> apply smooth dB software volume
				if player.IsHwMode() {
					out = softVol.ScalePCM(out, softVolBuf, int(atomic.LoadInt64(&atomicStationVolPct)))
				}

				switch {
				case xrunOccurred:
					out = bridgePCM(out, bridgeBuf, [2]int32{})
				case discontinuity:
					out = bridgePCM(out, bridgeBuf, previous)
				}
				previous, previousSeq = lastStereoFrame(out), f.seq
				hasPrevious, previousGap = true, f.isPLC

				if err := player.Write(out); err != nil {
					logf("[station-rx] aplay write failed: %v\n", err)
					player.Stop()
					break
				}

			case <-timer.C:
				out := silence10ms
				if actualHw {
					// Give arriving audio priority over padding. Leave deliberate
					// source pauses to the existing idle/rejoin path.
					packetAge := time.Now().UnixNano() - atomic.LoadInt64(&lastPacketNano)
					if len(queue) != 0 || packetAge > int64(hwGuardMaxGap) || !player.hwNeedsConcealment() {
						continue
					}
					if len(queue) != 0 {
						continue
					}
					out = out[:hwPeriodMs*192]
					atomic.AddUint64(&hwConcealment, 1)
				} else if syn3Stream.Load() {
					// After a dry input period, feed dmix at its playback cadence.
					// Ten milliseconds of PCM every twenty or twenty-five milliseconds
					// drains the mixer and can force the amplifier to restart.
					wait = 10 * time.Millisecond
					if len(queue) != 0 || player.PipeQueuedBytes() >= len(silence10ms) {
						continue
					}
				}
				atomic.AddUint64(&appStarvation, 1)
				if hasPrevious && previous != [2]int32{} {
					out = bridgePCM(out, bridgeBuf, previous)
				}
				previous = [2]int32{}
				hasPrevious, previousGap = true, true
				if err := player.Write(out); err != nil {
					player.Stop()
					break
				}
			}
		}

		timer.Stop()
		player.Stop()
		time.Sleep(15 * time.Millisecond)
	}
}
