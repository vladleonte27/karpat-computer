package desktop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// The live view: while at least one viewer is attached, one ffmpeg grabs the X
// screen at 20 fps and mpdecimate drops every frame where nothing changed, so a
// still desktop costs almost nothing and the cursor still moves smoothly. With
// no viewer, nothing runs at all.

const (
	streamFPS     = 20
	streamQuality = "4" // MJPEG qscale: sharp text at moderate size
)

// grabVariants are tried in order until this ffmpeg accepts one; the index that
// works is remembered. Later entries drop options older builds lack.
var grabVariants = [][]string{
	{"-vf", "mpdecimate=hi=576:lo=256:frac=0.33", "-fps_mode", "passthrough", "-pix_fmt", "yuvj444p"},
	{"-vf", "mpdecimate=hi=576:lo=256:frac=0.33", "-vsync", "passthrough", "-pix_fmt", "yuvj444p"},
	{"-pix_fmt", "yuvj444p"},
	{},
}

func grabArgs(disp string, w, h, variant int) []string {
	fps := streamFPS
	qual := streamQuality
	if runtime.NumCPU() <= 1 {
		fps = 12
		qual = "6"
	}
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "x11grab", "-draw_mouse", "1", "-framerate", fmt.Sprint(fps),
		"-video_size", fmt.Sprintf("%dx%d", w, h), "-i", disp,
	}
	args = append(args, grabVariants[variant]...)
	return append(args, "-threads", "1", "-c:v", "mjpeg", "-q:v", qual,
		"-flush_packets", "1", "-f", "image2pipe", "-")
}

// ViewerAttach registers a live viewer and starts the grabber for the first one.
func (m *Manager) ViewerAttach() {
	m.frameMu.Lock()
	m.viewerCount++
	var ctx context.Context
	if m.grabCancel == nil {
		ctx, m.grabCancel = context.WithCancel(context.Background())
		m.grabCtx = ctx
	}
	m.frameMu.Unlock()
	if ctx != nil {
		go m.runGrabLoop(ctx)
	}
}

// ViewerDetach unregisters a viewer and stops the grabber after the last one.
func (m *Manager) ViewerDetach() {
	m.frameMu.Lock()
	if m.viewerCount > 0 {
		m.viewerCount--
	}
	var cancel context.CancelFunc
	if m.viewerCount == 0 && m.grabCancel != nil {
		cancel = m.grabCancel
		m.grabCancel, m.grabCtx = nil, nil
	}
	m.frameMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *Manager) ViewerCount() int {
	m.frameMu.RLock()
	defer m.frameMu.RUnlock()
	return m.viewerCount
}

// LatestFrame returns the newest JPEG, its version and a channel closed when a newer one lands.
func (m *Manager) LatestFrame() ([]byte, uint64, <-chan struct{}) {
	m.frameMu.RLock()
	defer m.frameMu.RUnlock()
	return m.latestJPEG, m.frameVersion, m.frameCond
}

// publishFrame stores a frame unless it is byte-identical to the current one.
func (m *Manager) publishFrame(jpeg []byte) {
	m.frameMu.Lock()
	defer m.frameMu.Unlock()
	if bytes.Equal(jpeg, m.latestJPEG) {
		return
	}
	m.latestJPEG = jpeg
	m.frameVersion++
	close(m.frameCond)
	m.frameCond = make(chan struct{})
}

func (m *Manager) grabbing() bool {
	m.frameMu.RLock()
	defer m.frameMu.RUnlock()
	return m.grabCancel != nil
}

func (m *Manager) runGrabLoop(ctx context.Context) {
	defer func() {
		m.frameMu.Lock()
		if m.grabCtx == ctx { // ended on its own (desktop stopped): let the next viewer restart it
			m.grabCancel, m.grabCtx = nil, nil
		}
		m.frameMu.Unlock()
	}()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		<-ctx.Done() // nothing can grab the screen; CaptureFrame reports why
		return
	}
	for ctx.Err() == nil {
		st := m.Status()
		if !st.Running {
			return
		}
		m.frameMu.RLock()
		variant := m.grabVariant
		m.frameMu.RUnlock()

		var frames atomic.Int64
		var stderr limitedBuffer
		cmd := exec.CommandContext(ctx, ffmpeg, grabArgs(st.Display, st.Width, st.Height, variant)...)
		cmd.Env = m.baseEnv()
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		started := time.Now()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			if !sleepCtx(ctx, 2*time.Second) {
				return
			}
			continue
		}
		readMJPEGStream(stdout, func(f []byte) {
			frames.Add(1)
			m.publishFrame(f)
		})
		_ = cmd.Wait()
		if ctx.Err() != nil {
			return
		}
		if frames.Load() == 0 && time.Since(started) < 3*time.Second {
			if variant+1 < len(grabVariants) {
				fmt.Fprintf(os.Stderr, "karpat-computer: desktop stream: ffmpeg rejected grab variant %d (%s); trying a simpler one\n",
					variant, strings.TrimSpace(stderr.String()))
				m.frameMu.Lock()
				m.grabVariant = variant + 1
				m.frameMu.Unlock()
				continue
			}
			if !sleepCtx(ctx, 2*time.Second) {
				return
			}
			continue
		}
		if !sleepCtx(ctx, 300*time.Millisecond) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// limitedBuffer keeps the first 512 bytes written to it.
type limitedBuffer struct{ b bytes.Buffer }

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := 512 - l.b.Len(); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		l.b.Write(p[:room])
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.b.String() }

var (
	jpegSOI = []byte{0xFF, 0xD8}
	jpegEOI = []byte{0xFF, 0xD9}
)

// readMJPEGStream splits concatenated JPEGs (SOI .. EOI) as ffmpeg's image2pipe
// writes them. Entropy-coded data stuffs 0xFF bytes, so EOI only appears at the end.
func readMJPEGStream(r io.Reader, onFrame func([]byte)) {
	const maxFrame = 16 << 20
	buf := make([]byte, 0, 512<<10)
	chunk := make([]byte, 64<<10)
	scan := 0 // where to resume looking for EOI in buf
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for {
			start := bytes.Index(buf, jpegSOI)
			if start < 0 {
				if len(buf) > 0 && buf[len(buf)-1] == 0xFF {
					buf = append(buf[:0], 0xFF)
				} else {
					buf = buf[:0]
				}
				scan = 0
				break
			}
			if start > 0 {
				buf = append(buf[:0], buf[start:]...)
				scan = 0
			}
			from := scan
			if from < 2 {
				from = 2
			}
			end := bytes.Index(buf[from:], jpegEOI)
			if end < 0 {
				scan = len(buf) - 1
				if len(buf) > maxFrame {
					buf, scan = buf[:0], 0
				}
				break
			}
			end += from + 2
			frame := make([]byte, end)
			copy(frame, buf[:end])
			onFrame(frame)
			buf = append(buf[:0], buf[end:]...)
			scan = 0
		}
		if err != nil {
			return
		}
	}
}

// CaptureFrame returns a current JPEG of the whole desktop. While the live
// grabber runs it returns its newest frame (after a short wait for one showing
// the latest action); otherwise it grabs one frame with ffmpeg.
func (m *Manager) CaptureFrame(ctx context.Context, quality int) ([]byte, error) {
	st := m.Status()
	if !st.Running {
		return nil, errors.New("desktop not running")
	}
	if m.grabbing() {
		jpeg, _, ch := m.LatestFrame()
		if len(jpeg) > 0 {
			select {
			case <-ch:
			case <-time.After(180 * time.Millisecond):
			case <-ctx.Done():
			}
			if latest, _, _ := m.LatestFrame(); len(latest) > 0 {
				return latest, nil
			}
		}
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, errors.New("cannot capture the desktop: ffmpeg is not installed")
	}

	m.shotMu.Lock()
	defer m.shotMu.Unlock()
	q := "9"
	switch {
	case quality >= 85:
		q = "2"
	case quality >= 75:
		q = "3"
	case quality >= 65:
		q = "4"
	case quality >= 55:
		q = "6"
	}
	base := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "x11grab", "-draw_mouse", "1",
		"-video_size", fmt.Sprintf("%dx%d", st.Width, st.Height), "-i", st.Display,
		"-frames:v", "1"}
	tail := []string{"-c:v", "mjpeg", "-q:v", q, "-f", "image2pipe", "-"}
	var lastErr error
	for _, extra := range [][]string{{"-pix_fmt", "yuvj444p"}, nil} {
		args := append(append(append([]string(nil), base...), extra...), tail...)
		cmd := exec.CommandContext(ctx, ffmpeg, args...)
		cmd.Env = m.baseEnv()
		var stderr limitedBuffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err == nil && len(out) > 100 && bytes.HasPrefix(out, jpegSOI) {
			m.publishFrame(out)
			return out, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = fmt.Errorf("ffmpeg x11grab: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil, fmt.Errorf("failed to capture desktop frame: %w", lastErr)
}
