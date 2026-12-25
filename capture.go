package redeye

import (
	"log/slog"
	"sync"
	"sync/atomic"
)

// activeDevice is the camera device currently being captured.
var activeDevice atomic.Pointer[string]

// ActiveDevice returns the camera device currently being captured, or "" when
// the active source is not a camera (image, video, RTSP or no source at all).
func ActiveDevice() string {
	if p := activeDevice.Load(); p != nil {
		return *p
	}
	return ""
}

func setActiveDevice(device string) { activeDevice.Store(&device) }

// SourceOpener opens an image source.
type SourceOpener func() (ImgSrc, error)

// Capture is the sole owner of the active image source. It feeds frames to the
// outputs, handles camera hot-swaps, and closes every source exactly once.
// Run and Close must not be called concurrently.
type Capture struct {
	src        ImgSrc
	openDevice func(device string) (ImgSrc, error)

	// device and restore describe the last source that opened successfully,
	// so that it can be reopened if a switch fails.
	device  string
	restore SourceOpener
}

// NewCapture takes ownership of src. device is the camera device src was opened
// from ("" if src is not a camera) and restore reopens an equivalent source
// (nil if there is nothing to reopen).
func NewCapture(src ImgSrc, device string, restore SourceOpener) *Capture {
	c := &Capture{openDevice: openCamera, device: device, restore: restore}
	c.install(src, device)
	return c
}

func openCamera(device string) (ImgSrc, error) {
	cam, err := GetCam(device)
	if err != nil {
		return nil, err // avoid returning a non-nil ImgSrc holding a nil *Cam
	}
	return cam, nil
}

// Run feeds frames from the active source through the active pipeline to all
// outputs until done is closed or the source's frame channel is closed. A value
// received on switches replaces the source with that camera device.
//
// Outputs must receive from unbuffered channels and ignore nil frames.
//
// Run leaves the current source open, as outputs may still be using its last
// frame: call Close after the outputs have been closed.
func (c *Capture) Run(outputs []chan *Frame, switches <-chan string, done <-chan struct{}) {
	for {
		frameQ := c.src.Play()
		device := ""
	stream:
		for {
			select {
			case <-done:
				return
			case d, ok := <-switches:
				if !ok {
					switches = nil // disable: no more switches can arrive
					continue
				}
				device = d
				break stream
			case f, ok := <-frameQ:
				if !ok {
					return
				}
				for _, flt := range GetPipeline().Filters {
					f = flt.Filter(f)
				}
				var wg sync.WaitGroup
				for _, outQ := range outputs {
					wg.Add(1)
					go func(ch chan *Frame) {
						defer wg.Done()
						select {
						case ch <- f:
						case <-done:
						}
					}(outQ)
				}
				wg.Wait()
			}
		}

		// An output accepting a nil frame has finished with the previous one,
		// so the outgoing source's buffers can be safely released.
		for _, outQ := range outputs {
			select {
			case outQ <- nil:
			case <-done:
				return
			}
		}
		c.switchTo(device)
	}
}

// switchTo closes the current source before opening the new one, as a camera
// cannot be opened twice. If the new camera fails to open, the previous source
// is reopened; failing that, a NullSrc keeps the frame loop able to retry.
func (c *Capture) switchTo(device string) {
	c.Close()

	src, err := c.openDevice(device)
	if err == nil {
		c.device = device
		c.restore = func() (ImgSrc, error) { return c.openDevice(device) }
		c.install(src, device)
		slog.Info("camera switched", "device", device)
		return
	}
	slog.Error("camera switch failed", "device", device, "err", err)

	if c.restore != nil {
		src, err = c.restore()
		if err == nil {
			c.install(src, c.device)
			slog.Info("previous source restored", "device", c.device)
			return
		}
		slog.Error("failed to restore previous source", "device", c.device, "err", err)
	}
	c.install(NewNullSrc(), "")
}

// install makes src the active source, updating the snapshot target and active device.
func (c *Capture) install(src ImgSrc, device string) {
	c.src = src
	s, _ := src.(Snapper) // nil if src cannot snap
	SetSnapper(s)
	setActiveDevice(device)
}

// Close releases the active source. It is safe to call more than once.
func (c *Capture) Close() error {
	if c.src == nil {
		return nil
	}
	SetSnapper(nil)
	setActiveDevice("")
	src := c.src
	c.src = nil
	return src.Close()
}
