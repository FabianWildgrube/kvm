package kvm

import (
	"context"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jetkvm/kvm/internal/fmp4"
	"github.com/jetkvm/kvm/internal/ota"
	"github.com/jetkvm/kvm/internal/videofanout"
	"github.com/rs/zerolog"
)

const (
	testSPS1080p = "67640028acd940780227e5c05a808080a0000003002000000781e30632c0"
	testSPS720p  = "6764001facd9405005bb011000000300100000030300f1831960"
	testPPS      = "68ee3c80"
)

func testKeyframe(t *testing.T, sps string) videofanout.Frame {
	t.Helper()
	data, err := hex.DecodeString("00000001" + sps + "00000001" + testPPS + "00000001" + "6588840010")
	if err != nil {
		t.Fatal(err)
	}
	return videofanout.Frame{Data: data, Duration: 16 * time.Millisecond, Keyframe: true}
}

func TestWSVideoStreamRecoversFromFullQueue(t *testing.T) {
	logger := zerolog.Nop()
	hub := videofanout.NewHub()
	sub := hub.Subscribe()
	defer hub.Unsubscribe(sub)
	transport := newWSTransport(nil, &logger)
	stream := wsVideoStream{transport: transport, sub: sub, muxer: fmp4.NewMuxer()}

	inter := videofanout.Frame{Data: []byte{0, 0, 0, 1, 0x41, 0x9a, 0x10}, Duration: 16 * time.Millisecond}
	write := func(frame videofanout.Frame) {
		t.Helper()
		if err := stream.write(frame); err != nil {
			t.Fatal(err)
		}
	}
	drain := func() []byte {
		channels := []byte{}
		for len(transport.video) > 0 {
			channels = append(channels, (<-transport.video).channel)
		}
		return channels
	}
	expect := func(step string, want ...byte) {
		t.Helper()
		if got := drain(); !slices.Equal(got, want) {
			t.Fatalf("%s: queued channels %v, want %v", step, got, want)
		}
	}
	fill := func() {
		for transport.enqueueVideo(wsChannelVideoSegment, nil) {
		}
	}

	write(testKeyframe(t, testSPS1080p))
	expect("first keyframe", wsChannelControl, wsChannelVideoInit, wsChannelVideoSegment)

	fill()
	write(inter)
	if !sub.NeedsResync() {
		t.Fatal("a dropped frame did not request a resync")
	}
	drain()
	write(inter)
	expect("inter frame after a drop")
	write(testKeyframe(t, testSPS1080p))
	expect("keyframe after a drop", wsChannelVideoSegment)

	fill()
	write(testKeyframe(t, testSPS720p))
	drain()
	write(testKeyframe(t, testSPS720p))
	expect("keyframe after a dropped format change", wsChannelControl, wsChannelVideoInit, wsChannelVideoSegment)
}

type keyframeNative struct {
	recordingNative
	requested chan struct{}
}

func (n *keyframeNative) VideoRequestKeyframe() error {
	n.requested <- struct{}{}
	return nil
}

func TestStreamSocketClosesOnTakeover(t *testing.T) {
	st := setupSessionTimeoutTest(t, "password", 15)
	previousNative, previousOTA, previousRelease := nativeInstance, otaState, releaseHeldInput
	t.Cleanup(func() {
		nativeInstance, otaState, releaseHeldInput = previousNative, previousOTA, previousRelease
	})
	native := &keyframeNative{requested: make(chan struct{}, 8)}
	nativeInstance = native
	otaState = &ota.State{}
	releaseHeldInput = func() {}
	server := st.signalingServer()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + streamSocketPath

	if _, _, err := websocket.Dial(ctx, url, nil); err == nil {
		t.Fatal("stream socket accepted a client without a login")
	}

	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Cookie": {"authToken=" + st.token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	conn.SetReadLimit(wsReadLimit)
	awaitEvents := func(names ...string) error {
		for len(names) > 0 {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return err
			}
			names = slices.DeleteFunc(names, func(name string) bool {
				return data[0] == wsChannelRPC && strings.Contains(string(data), `"method":"`+name+`"`)
			})
		}
		return nil
	}
	if err := awaitEvents("otaState", "videoInputState", "usbState", "deviceCapabilities"); err != nil {
		t.Fatalf("waiting for the connect-time state: %v", err)
	}
	select {
	case <-native.requested:
	case <-ctx.Done():
		t.Fatal("no keyframe was requested for the new viewer")
	}

	takeOverCurrentSession(newBaseSession())
	if err := awaitEvents("otherSessionConnected"); err != nil {
		t.Fatalf("waiting for the takeover event: %v", err)
	}
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		t.Fatal("stream socket stayed open after a takeover")
	}
}
