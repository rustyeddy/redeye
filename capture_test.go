package redeye

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSrc struct {
	frames chan *Frame
	closed int
}

func newFakeSrc() *fakeSrc { return &fakeSrc{frames: make(chan *Frame)} }

func (f *fakeSrc) Play() chan *Frame { return f.frames }
func (f *fakeSrc) IsRunning() bool   { return f.closed == 0 }
func (f *fakeSrc) Close() error      { f.closed++; return nil }
func (f *fakeSrc) Snap(string) error { return nil }

// fakeCameras opens a new fakeSrc per successful open and records each attempt.
type fakeCameras struct {
	broken   map[string]bool
	attempts []string
	opened   []*fakeSrc
	notify   chan *fakeSrc // if set, receives each opened source
}

func (f *fakeCameras) open(device string) (ImgSrc, error) {
	f.attempts = append(f.attempts, device)
	// The outgoing source must be released before another one is opened.
	for _, s := range f.opened {
		if s.closed != 1 {
			return nil, errors.New("previous source still open")
		}
	}
	if f.broken[device] {
		return nil, errors.New("no such device")
	}
	s := newFakeSrc()
	f.opened = append(f.opened, s)
	if f.notify != nil {
		f.notify <- s
	}
	return s, nil
}

func newTestCapture(t *testing.T, cams *fakeCameras, device string) *Capture {
	t.Helper()
	t.Cleanup(func() { SetSnapper(nil); setActiveDevice("") })
	src, err := cams.open(device)
	require.NoError(t, err)
	c := NewCapture(src, device, func() (ImgSrc, error) { return cams.open(device) })
	c.openDevice = cams.open
	return c
}

func TestCaptureSwitchClosesEachSourceOnce(t *testing.T) {
	cams := &fakeCameras{}
	c := newTestCapture(t, cams, "a")

	c.switchTo("b")
	c.switchTo("c")
	assert.Equal(t, "c", ActiveDevice())
	assert.Same(t, cams.opened[2], getSnapper())

	require.NoError(t, c.Close())
	require.NoError(t, c.Close())
	require.Len(t, cams.opened, 3)
	for _, s := range cams.opened {
		assert.Equal(t, 1, s.closed)
	}
	assert.Nil(t, getSnapper())
	assert.Empty(t, ActiveDevice())
}

func TestCaptureFailedSwitchRestoresPreviousAndRetries(t *testing.T) {
	cams := &fakeCameras{broken: map[string]bool{"b": true}}
	c := newTestCapture(t, cams, "a")
	defer c.Close()

	c.switchTo("b")
	assert.Equal(t, []string{"a", "b", "a"}, cams.attempts)
	assert.Equal(t, "a", ActiveDevice())
	assert.Same(t, cams.opened[1], getSnapper())

	cams.broken["b"] = false
	c.switchTo("b")
	assert.Equal(t, "b", ActiveDevice())
	assert.Same(t, cams.opened[2], getSnapper())
}

func TestCaptureFailedRestoreLeavesNoSourceButRetryable(t *testing.T) {
	cams := &fakeCameras{}
	c := newTestCapture(t, cams, "a")
	defer c.Close()
	cams.broken = map[string]bool{"a": true, "b": true}

	c.switchTo("b")
	assert.IsType(t, &NullSrc{}, c.src)
	assert.Empty(t, ActiveDevice())
	assert.Nil(t, getSnapper())

	cams.broken = nil
	c.switchTo("b")
	assert.Equal(t, "b", ActiveDevice())
	assert.NotNil(t, getSnapper())
}

func TestCaptureRunSurvivesFailedSwitch(t *testing.T) {
	SetPipeline(&Pipeline{})
	cams := &fakeCameras{broken: map[string]bool{"bad": true}}
	c := newTestCapture(t, cams, "a")
	cams.notify = make(chan *fakeSrc, 2)

	out := make(chan *Frame)
	switches := make(chan string)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.Run([]chan *Frame{out}, switches, done)
	}()

	// switchAndStream requests a switch, then checks that a frame from the
	// newly opened source reaches the output.
	switchAndStream := func(device string) {
		select {
		case switches <- device:
		case <-time.After(time.Second):
			t.Fatal("frame loop is not accepting switches")
		}
		assert.Nil(t, receive(t, out), "outputs are drained before the source is closed")

		var src *fakeSrc
		select {
		case src = <-cams.notify:
		case <-time.After(time.Second):
			t.Fatal("no source was opened")
		}
		frame := &Frame{}
		select {
		case src.frames <- frame:
		case <-time.After(time.Second):
			t.Fatal("frame loop is not reading the new source")
		}
		assert.Same(t, frame, receive(t, out))
	}

	switchAndStream("bad") // restores "a"
	switchAndStream("b")

	close(done)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Run did not return")
	}

	require.Len(t, cams.opened, 3)
	assert.Zero(t, cams.opened[2].closed, "Run leaves the final source for Close")
	require.NoError(t, c.Close())
	for _, s := range cams.opened {
		assert.Equal(t, 1, s.closed)
	}
}

// startRun runs c in the background and returns a channel closed when Run returns.
func startRun(c *Capture, out chan *Frame, switches <-chan string, done <-chan struct{}) <-chan struct{} {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.Run([]chan *Frame{out}, switches, done)
	}()
	return stopped
}

// sendFrame delivers a frame from src, failing if the frame loop isn't reading.
func sendFrame(t *testing.T, src *fakeSrc) *Frame {
	t.Helper()
	frame := &Frame{}
	select {
	case src.frames <- frame:
	case <-time.After(time.Second):
		t.Fatal("frame loop is not reading the source")
	}
	return frame
}

func waitStopped(t *testing.T, stopped <-chan struct{}) {
	t.Helper()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Run did not return")
	}
}

func TestCaptureRunStopsWithStalledOutput(t *testing.T) {
	SetPipeline(&Pipeline{})
	cams := &fakeCameras{}
	c := newTestCapture(t, cams, "a")
	defer c.Close()

	done := make(chan struct{})
	stopped := startRun(c, make(chan *Frame), nil, done) // output is never read

	sendFrame(t, cams.opened[0])
	close(done)
	waitStopped(t, stopped)
}

func TestCaptureRunIgnoresClosedSwitches(t *testing.T) {
	SetPipeline(&Pipeline{})
	cams := &fakeCameras{}
	c := newTestCapture(t, cams, "a")
	defer c.Close()

	out := make(chan *Frame)
	switches := make(chan string)
	close(switches)
	done := make(chan struct{})
	stopped := startRun(c, out, switches, done)

	// Repeated frames give the loop ample chance to observe the closed channel.
	for range 20 {
		frame := sendFrame(t, cams.opened[0])
		assert.Same(t, frame, receive(t, out))
	}
	close(done)
	waitStopped(t, stopped)
	assert.Equal(t, []string{"a"}, cams.attempts)
}

func receive(t *testing.T, out <-chan *Frame) *Frame {
	t.Helper()
	select {
	case f := <-out:
		return f
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for output")
		return nil
	}
}

func TestCameraDeviceHandlerDoesNotChangeActiveDevice(t *testing.T) {
	setActiveDevice("a")
	configured := Config.VideoDevice
	Config.VideoDevice = "configured"
	t.Cleanup(func() {
		Config.VideoDevice = configured
		setActiveDevice("")
		select {
		case <-cameraSwitchCh:
		default:
		}
	})
	mux := http.NewServeMux()
	RegisterAPIRoutes(mux)

	// The latest request wins when one is already pending.
	for _, device := range []string{"b", "c"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/camera/device?device="+device, nil))
		require.Equal(t, http.StatusOK, rr.Code)
	}
	assert.Equal(t, "c", <-cameraSwitchCh)
	assert.Equal(t, "a", ActiveDevice())

	// /api/cameras reports the actual device; config reports the setting.
	for path, want := range map[string]string{
		"/api/cameras":       `"current":"a"`,
		"/api/camera/config": `"video-device":"configured"`,
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Contains(t, rr.Body.String(), want, path)
	}
}
