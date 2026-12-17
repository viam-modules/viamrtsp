package viamrtsp

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/erh/viamupnp"
	"github.com/koron/go-ssdp"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/test"
)

func testH264Format() *format.H264 {
	return &format.H264{
		PayloadTyp:        96,
		PacketizationMode: 1,
		SPS: []uint8{
			0x67, 0x64, 0x00, 0x15, 0xac, 0xb2, 0x03, 0xc1,
			0x1f, 0xd6, 0x02, 0xdc, 0x08, 0x08, 0x16, 0x94,
			0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03,
			0x00, 0xf0, 0x3c, 0x58, 0xb9, 0x20,
		},
		PPS: []uint8{0x68, 0xeb, 0xc3, 0xcb, 0x22, 0xc0},
	}
}

// startMock starts a mock H264 server on 127.0.0.1:port.
func startMock(t *testing.T, port string, logger logging.Logger) func() {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", port)
	bURL, err := base.ParseURL("rtsp://" + addr)
	test.That(t, err, test.ShouldBeNil)
	h, closeFunc := NewMockH264ServerHandler(t, testH264Format(), bURL, logger)
	h.S.RTSPAddress = addr
	test.That(t, h.S.Start(), test.ShouldBeNil)
	return closeFunc
}

func upnpDevices(hosts ...string) []viamupnp.UPNPDevice {
	devices := make([]viamupnp.UPNPDevice, 0, len(hosts))
	for _, h := range hosts {
		loc := "http://" + net.JoinHostPort(h, "49152") + "/desc.xml"
		devices = append(devices, viamupnp.UPNPDevice{Service: ssdp.Service{Location: loc}})
	}
	return devices
}

func TestResolveAddressReturnsEveryMatch(t *testing.T) {
	logger := logging.NewTestLogger(t)
	ctx := context.WithValue(context.Background(), viamupnp.FindAllTestKey, upnpDevices("10.1.100.92", "172.16.91.241"))

	c := Config{Address: "rtsp://UPNP_DISCOVER:8554/vis.1"}
	test.That(t, c.usesUPNPDiscovery(), test.ShouldBeTrue)
	urls, err := c.resolveAddress(ctx, logger)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(urls), test.ShouldEqual, 2)
	test.That(t, urls[0].String(), test.ShouldEqual, "rtsp://10.1.100.92:8554/vis.1")
	test.That(t, urls[1].String(), test.ShouldEqual, "rtsp://172.16.91.241:8554/vis.1")

	c = Config{Address: "rtsp://192.168.1.5:554/stream"}
	test.That(t, c.usesUPNPDiscovery(), test.ShouldBeFalse)
	urls, err = c.resolveAddress(ctx, logger)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, len(urls), test.ShouldEqual, 1)
	test.That(t, urls[0].Host, test.ShouldEqual, "192.168.1.5:554")
}

func TestOrderCandidatesPutsCurrentLast(t *testing.T) {
	mk := func(s string) *base.URL {
		u, err := base.ParseURL(s)
		test.That(t, err, test.ShouldBeNil)
		return u
	}
	a, b, c := mk("rtsp://a:1/x"), mk("rtsp://b:1/x"), mk("rtsp://c:1/x")

	got := orderCandidates([]*base.URL{a, b, c}, mk("rtsp://a:1/x"))
	test.That(t, []string{got[0].Host, got[1].Host, got[2].Host}, test.ShouldResemble, []string{"b:1", "c:1", "a:1"})

	got = orderCandidates([]*base.URL{a, b}, mk("rtsp://z:1/x"))
	test.That(t, []string{got[0].Host, got[1].Host}, test.ShouldResemble, []string{"a:1", "b:1"})
}

func TestShouldRediscover(t *testing.T) {
	rc := &rtspCamera{}
	rc.unhealthyRounds = rediscoverAfterUnhealthyRounds
	test.That(t, rc.shouldRediscover(), test.ShouldBeFalse) // fixed address: never

	rc.discover = func(context.Context) ([]*base.URL, error) { return nil, nil }
	test.That(t, rc.shouldRediscover(), test.ShouldBeTrue)

	rc.unhealthyRounds = rediscoverAfterUnhealthyRounds - 1
	test.That(t, rc.shouldRediscover(), test.ShouldBeFalse) // not unhealthy long enough

	rc.unhealthyRounds = rediscoverAfterUnhealthyRounds
	rc.lastDiscovery = time.Now()
	test.That(t, rc.shouldRediscover(), test.ShouldBeFalse) // rate limited
}

// TestUPNPConstructorSkipsUnreachableMatch covers the boot case: the first device that matches the
// query isn't reachable, but a later one is. The first match is ::1, where nothing listens (the
// mock binds 127.0.0.1 only), so connecting to it fails fast whether or not the host has IPv6.
func TestUPNPConstructorSkipsUnreachableMatch(t *testing.T) {
	SetLibAVLogLevelFatal()
	logger := logging.NewTestLogger(t)
	port := mustPort(t, freeLocalTCPAddr(t))
	defer startMock(t, port, logger)()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, viamupnp.FindAllTestKey, upnpDevices("::1", "127.0.0.1"))

	config := resource.NewEmptyConfig(camera.Named("flir"), ModelAgnostic)
	config.ConvertedAttributes = &Config{Address: "rtsp://UPNP_DISCOVER:" + port + "/stream1"}
	cam, err := NewRTSPCamera(ctx, nil, config, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, cam.Close(context.Background()), test.ShouldBeNil) }()

	rc := cam.(*rtspCamera)
	rc.closeMu.RLock()
	host := rc.u.Hostname()
	rc.closeMu.RUnlock()
	test.That(t, host, test.ShouldEqual, "127.0.0.1")
}

// TestUPNPRediscoversAfterCameraDisappears covers the field failure: the camera found at startup
// goes away for good, and discovery now finds a different, reachable device. The two "cameras" are
// mock servers on different loopback ports, since not every CI host has more than one loopback
// address; the substituted discovery returns the second one's URL directly.
func TestUPNPRediscoversAfterCameraDisappears(t *testing.T) {
	SetLibAVLogLevelFatal()
	logger := logging.NewTestLogger(t)

	origReconnect, origNoFrame, origMinRediscovery, origNewDiscover := reconnectIntervalDuration, noFrameTimeout,
		minRediscoveryInterval, newDiscoverFunc
	reconnectIntervalDuration = 20 * time.Millisecond
	noFrameTimeout = 400 * time.Millisecond
	minRediscoveryInterval = 0
	defer func() {
		reconnectIntervalDuration, noFrameTimeout, minRediscoveryInterval, newDiscoverFunc = origReconnect, origNoFrame,
			origMinRediscovery, origNewDiscover
	}()

	firstPort := mustPort(t, freeLocalTCPAddr(t))
	secondPort := mustPort(t, freeLocalTCPAddr(t))
	secondURL, err := base.ParseURL("rtsp://" + net.JoinHostPort("127.0.0.1", secondPort) + "/stream1")
	test.That(t, err, test.ShouldBeNil)

	discoverCalls := make(chan struct{}, 100)
	newDiscoverFunc = func(*Config, logging.Logger) func(context.Context) ([]*base.URL, error) {
		return func(context.Context) ([]*base.URL, error) {
			discoverCalls <- struct{}{}
			return []*base.URL{secondURL}, nil
		}
	}

	closeFirst := startMock(t, firstPort, logger)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	initCtx := context.WithValue(ctx, viamupnp.FindAllTestKey, upnpDevices("127.0.0.1"))
	config := resource.NewEmptyConfig(camera.Named("flir"), ModelAgnostic)
	config.ConvertedAttributes = &Config{Address: "rtsp://UPNP_DISCOVER:" + firstPort + "/stream1"}
	cam, err := NewRTSPCamera(initCtx, nil, config, logger)
	test.That(t, err, test.ShouldBeNil)
	defer func() { test.That(t, cam.Close(context.Background()), test.ShouldBeNil) }()
	rc := cam.(*rtspCamera)

	currentHost := func() string {
		rc.closeMu.RLock()
		defer rc.closeMu.RUnlock()
		return rc.u.Host
	}
	test.That(t, currentHost(), test.ShouldEqual, net.JoinHostPort("127.0.0.1", firstPort))

	closeFirst()
	defer startMock(t, secondPort, logger)()

	for ctx.Err() == nil && currentHost() != secondURL.Host {
		time.Sleep(50 * time.Millisecond)
	}
	test.That(t, currentHost(), test.ShouldEqual, secondURL.Host)
	test.That(t, len(discoverCalls), test.ShouldBeGreaterThan, 0)

	// And frames flow from the new camera.
	for ctx.Err() == nil {
		if _, err := camera.DecodeImageFromCamera(ctx, cam, nil, nil); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	test.That(t, ctx.Err(), test.ShouldBeNil)
}

func mustPort(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	test.That(t, err, test.ShouldBeNil)
	return port
}
