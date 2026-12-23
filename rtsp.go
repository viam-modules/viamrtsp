// Package viamrtsp implements RTSP camera support in a Viam module
package viamrtsp

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v4"
	"github.com/bluenviron/gortsplib/v4/pkg/base"
	"github.com/bluenviron/gortsplib/v4/pkg/description"
	"github.com/bluenviron/gortsplib/v4/pkg/format"
	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v4/pkg/format/rtph265"
	"github.com/bluenviron/gortsplib/v4/pkg/liberrors"
	"github.com/bluenviron/mediacommon/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/pkg/codecs/h265"
	"github.com/erh/viamupnp"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/viam-modules/viamrtsp/formatprocessor"
	"github.com/viam-modules/viamrtsp/registry"
	"github.com/viam-modules/video-store/videostore"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/camera/rtppassthrough"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/gostream"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/pointcloud"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/discovery"
	"go.viam.com/rdk/spatialmath"
	rutils "go.viam.com/rdk/utils"
	"go.viam.com/utils"
)

const (
	// reconnectIntervalSeconds is the interval in secs to wait before reconnecting the background worker.
	reconnectIntervalSeconds = 5
	// noFrameTimeoutSeconds is how long we let a stream go without a frame before reconnecting.
	// While frames keep arriving we leave the connection alone, even if OPTIONS fails: some cameras
	// (e.g. FLIR) never answer OPTIONS while streaming fine.
	noFrameTimeoutSeconds = 10
	// webRTCPayloadMaxSize is the maximum size of a WebRTC RTP payload, calculated as 1200 - 12 (RTP header).
	webRTCPayloadMaxSize = 1188
	// defaultPayloadType is the default payload type for RTP packets.
	defaultPayloadType = 96
	// h264NALUTypeMask is the mask to extract the NALU type from the first byte of an H264 NALU.
	h264NALUTypeMask = 0x1F
	// initialFramePoolSize is the initial size of the frame pool.
	initialFramePoolSize = 5
	// defaultMPEG4ProfileLevelID is the default profile-level-id value for MPEG4 video
	// as specified in RFC 6416 Section 7.1 https://datatracker.ietf.org/doc/html/rfc6416#section-7.1
	defaultMPEG4ProfileLevelID = 1
	// allowed transport protocol strings.
	transportTCP          = "tcp"
	transportUDP          = "udp"
	transportUDPMulticast = "udp-multicast"
	// upnpDiscoverHost is the placeholder host in rtsp_address that asks for UPnP discovery.
	upnpDiscoverHost = "UPNP_DISCOVER"
	// rediscoverAfterUnhealthyRounds is how many consecutive unhealthy reconnect rounds a
	// UPNP_DISCOVER camera tolerates before running discovery again. The device it found may have
	// gone away (its network dropped) or moved (new DHCP lease), and another match may now be
	// reachable.
	rediscoverAfterUnhealthyRounds = 3
)

var (
	reconnectIntervalDuration = reconnectIntervalSeconds * time.Second
	noFrameTimeout            = noFrameTimeoutSeconds * time.Second
	// minRediscoveryInterval rate-limits UPnP discovery while a camera stays unreachable.
	minRediscoveryInterval = 30 * time.Second
	// discoveryTimeout bounds one UPnP discovery run.
	discoveryTimeout = 15 * time.Second
)

var (
	// Family is the namespace family for the viamrtsp module.
	Family = resource.ModelNamespace("viam").WithFamily("viamrtsp")
	// ModelAgnostic selects the best available codec.
	ModelAgnostic = Family.WithModel("rtsp")
	// ModelH264 uses the h264 codec.
	ModelH264 = Family.WithModel("rtsp-h264")
	// ModelH265 uses the h265 codec.
	ModelH265 = Family.WithModel("rtsp-h265")
	// ModelMJPEG uses the mjpeg codec.
	ModelMJPEG = Family.WithModel("rtsp-mjpeg")
	// ModelMPEG4 uses the mpeg4 codec.
	ModelMPEG4 = Family.WithModel("rtsp-mpeg4")
	// Models is a slice containing the above available models.
	Models = []resource.Model{ModelAgnostic, ModelH264, ModelH265, ModelMJPEG, ModelMPEG4}
	// ErrH264PassthroughNotEnabled is an error indicating H264 passthrough is not enabled.
	ErrH264PassthroughNotEnabled = errors.New("H264 passthrough is not enabled")
	// allowedTransports is a list of valid transport protocols for the RTSP camera.
	allowedTransports = []string{
		transportTCP,
		transportUDP,
		transportUDPMulticast,
	}
)

func init() {
	for _, model := range Models {
		resource.RegisterComponent(camera.API, model, resource.Registration[camera.Camera, *Config]{
			Constructor: NewRTSPCamera,
		})
	}
}

type videoStoreStorageConfig struct {
	SizeGB      int    `json:"size_gb"`
	UploadPath  string `json:"upload_path,omitempty"`
	StoragePath string `json:"storage_path,omitempty"`
}

type videoStoreConfig struct {
	Storage videoStoreStorageConfig `json:"storage"`
}

// Resolution is the frame size of the video stream.
type Resolution struct {
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
}

// Config are the config attributes for an RTSP camera model.
type Config struct {
	Address          string `json:"rtsp_address"`
	RTPPassthrough   *bool  `json:"rtp_passthrough"`
	LazyDecode       bool   `json:"lazy_decode,omitempty"`
	IframeOnlyDecode bool   `json:"i_frame_only_decode,omitempty"`

	FrameRate    int                  `json:"frame_rate,omitempty"`
	Resolution   *Resolution          `json:"resolution,omitempty"` // Use a pointer here
	Codec        string               `json:"codec,omitempty"`
	Query        viamupnp.DeviceQuery `json:"query,omitempty"`
	DiscoveryDep string               `json:"discovery_dep,omitempty"`

	VideoStore *videoStoreConfig `json:"video_store,omitempty"`
	// New attribute to specify allowed transports: "tcp", "udp", "udp-multicast"
	Transports []string `json:"transports,omitempty"`
}

// CodecFormat contains a pointer to a format and the corresponding FFmpeg codec.
type codecFormat struct {
	formatPointer interface{}
	codec         videoCodec
}

func isValidTransport(transport string) bool {
	return slices.Contains(allowedTransports, strings.ToLower(transport))
}

// Validate checks to see if the attributes of the model are valid.
func (conf *Config) Validate(path string) ([]string, []string, error) {
	_, err := base.ParseURL(conf.Address)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid address '%s' for component at path '%s': %w", conf.Address, path, err)
	}

	for _, t := range conf.Transports {
		if !isValidTransport(t) {
			return nil, nil, fmt.Errorf("invalid transport '%s' for component at path '%s', allowed values are: tcp, udp, udp-multicast", t, path)
		}
	}

	var deps []string
	if conf.DiscoveryDep != "" {
		deps = []string{conf.DiscoveryDep}
	}

	return deps, nil, nil
}

func (conf *Config) parseAndFixAddress(ctx context.Context, logger logging.Logger) (*base.URL, error) {
	candidates, err := conf.resolveAddress(ctx, logger)
	if err != nil {
		return nil, err
	}
	return candidates[0], nil
}

// newDiscoverFunc builds the rediscovery function for a UPNP_DISCOVER camera. It is a variable so
// tests can substitute a fake network.
var newDiscoverFunc = func(conf *Config, logger logging.Logger) func(context.Context) ([]*base.URL, error) {
	return func(ctx context.Context) ([]*base.URL, error) {
		return conf.resolveAddress(ctx, logger)
	}
}

// usesUPNPDiscovery reports whether rtsp_address names UPNP_DISCOVER as its host, meaning the real
// host is found with a UPnP query rather than fixed in config.
func (conf *Config) usesUPNPDiscovery() bool {
	u, err := base.ParseURL(conf.Address)
	return err == nil && u.Hostname() == upnpDiscoverHost
}

// resolveAddress returns the URLs to try for this camera. A fixed address yields one URL. A
// UPNP_DISCOVER address yields one URL per matching device, in discovery order, because more than
// one device can match the query (e.g. two FLIR cameras on different networks).
func (conf *Config) resolveAddress(ctx context.Context, logger logging.Logger) ([]*base.URL, error) {
	u, err := base.ParseURL(conf.Address)
	if err != nil {
		return nil, err
	}

	// TODO: remove this & query logic
	if u.Hostname() != upnpDiscoverHost {
		return []*base.URL{u}, nil
	}

	hosts, _, err := viamupnp.FindHost(ctx, logger, []viamupnp.DeviceQuery{conf.Query}, false)
	if err != nil {
		return nil, err
	}

	candidates := make([]*base.URL, 0, len(hosts))
	for _, host := range hosts {
		c := u.Clone()
		if p := u.Port(); p == "" {
			c.Host = host
		} else {
			c.Host = net.JoinHostPort(host, p)
		}
		candidates = append(candidates, c)
	}
	return candidates, nil
}

type (
	unitSubscriberFunc func(formatprocessor.Unit)
	bufAndCB           struct {
		cb  unitSubscriberFunc
		buf *rtppassthrough.Buffer
	}
)

type cache struct {
	mimeType         string
	bytes            []byte
	responseMimeType string
}

// rtspCamera contains the rtsp client, and the reader function that fulfills the camera interface.
type rtspCamera struct {
	resource.Named
	resource.AlwaysRebuild
	model resource.Model
	gostream.VideoReader
	// u is the URL currently streamed from. For a UPNP_DISCOVER address the reconnect worker may
	// replace it with another discovered device; it is written under closeMu.
	u *base.URL
	// discover re-resolves the configured address into candidate URLs. It is nil unless the address
	// uses UPNP_DISCOVER. Only the reconnect worker calls it after construction.
	discover func(ctx context.Context) ([]*base.URL, error)
	// unhealthyRounds counts consecutive reconnect-worker rounds with no frames. Worker-owned.
	unhealthyRounds int
	// lastDiscovery is when discover last ran. Worker-owned.
	lastDiscovery    time.Time
	lazyDecode       bool
	iframeOnlyDecode bool

	closeMu      sync.RWMutex
	videoRequest *videoRequest
	auMu         sync.Mutex
	au           [][]byte
	client       *gortsplib.Client
	rawDecoder   *decoder
	// h264Media is the RTSP media track for H264.
	h264Media *description.Media
	// firSeqNum holds the last FIR sequence number (0–255), wraps per RFC 5104.
	firSeqNum atomic.Uint32

	cancelCtx  context.Context
	cancelFunc context.CancelFunc

	activeBackgroundWorkers sync.WaitGroup

	// latestFrameMu protects critical sections where frame state changes (e.g. ref counting) need to be atomic
	// with swapping out the latest frame.
	latestFrameMu    sync.Mutex
	latestMJPEGBytes atomic.Pointer[[]byte]
	latestFrame      *avFrameWrapper
	latestFrameCache cache
	// We use a pool data structure to amortize the malloc cost of AVFrames and reduce pressure on memory
	// management. We create one pool for the entire lifetime of the RTSP camera. Additionally, frames
	// from the pool may be for a resolution that does not match the current image. The user of the pool
	// is responsible for the underlying frame contents and further initializing it and/or throwing it away.
	avFramePool *framePool

	mimeHandler *mimeHandler

	logger logging.Logger

	// lastFrameTime is the UnixNano time of the last received frame, and the single source of truth
	// for liveness. The reconnect worker only reconnects once frames stop; Image() uses it to avoid
	// returning stale frames. A stream that keeps delivering frames is never reconnected.
	lastFrameTime atomic.Int64

	rtpPassthrough              bool
	currentCodec                atomic.Int64
	rtpPassthroughCtx           context.Context
	rtpPassthroughCancelCauseFn context.CancelCauseFunc

	subsMu       sync.RWMutex
	bufAndCBByID map[rtppassthrough.SubscriptionID]bufAndCB

	preferredTransports []*gortsplib.Transport

	// lossMonitor aggregates RTP packet-loss stats into periodic, actionable log messages.
	lossMonitor *lossMonitor
}

// Close closes the camera. It always returns nil, but because of Close() interface, it needs to return an error.
func (rc *rtspCamera) Close(_ context.Context) error {
	if err := registry.Global.Remove(rc.Name().String()); err != nil {
		rc.logger.Errorf("error removing camera from global registry: %s", err.Error())
	}
	rc.cancelFunc()
	// Wait for the reconnect worker to exit before taking closeMu. The worker grabs closeMu while
	// reconnecting, so holding it here would deadlock.
	rc.activeBackgroundWorkers.Wait()
	rc.closeMu.Lock()
	rc.unsubscribeAll()
	rc.closeConnection()
	rc.mimeHandler.close()
	// Clean up latestFrame cache if it exists. This is necessary to ensure that the frame is properly
	// freed when the avFramePool is closed.
	rc.latestFrameMu.Lock()
	if rc.latestFrame != nil {
		if refCount := rc.latestFrame.decrementRefs(); refCount == 0 {
			rc.avFramePool.put(rc.latestFrame)
		}
		rc.latestFrame = nil
	}
	rc.latestFrameMu.Unlock()
	rc.avFramePool.close()
	rc.closeMu.Unlock()
	rc.videoRequest.clear()
	return nil
}

// clientReconnectBackgroundWorker reconnects the client when the stream stops delivering frames.
// A stream that produced a frame within noFrameTimeout is healthy and left alone, regardless of the
// OPTIONS probe. Only once frames stop do we probe OPTIONS (for the log) and reconnect.
func (rc *rtspCamera) clientReconnectBackgroundWorker(codecInfo videoCodec) {
	rc.activeBackgroundWorkers.Add(1)
	utils.ManagedGo(func() {
		for utils.SelectContextOrWait(rc.cancelCtx, reconnectIntervalDuration) {
			// Frames still arriving means the stream is healthy, so leave it alone even if OPTIONS
			// would fail. Reconnecting a working stream just churns it.
			if since := rc.timeSinceLastFrame(); since < noFrameTimeout {
				rc.unhealthyRounds = 0
				continue
			}
			rc.unhealthyRounds++

			// Frames stopped. Probe OPTIONS for a better log message, then reconnect either way.
			reason := fmt.Sprintf("no frames received in %s", noFrameTimeout)
			if rc.client == nil {
				reason = "RTSP client is not connected"
			} else {
				res, err := rc.client.Options(rc.u)
				// Nick S:
				// This error happens all the time on hardware we need to support & does not affect
				// the performance of camera streaming. As a result, we ignore this error specifically
				var errClientInvalidState liberrors.ErrClientInvalidState
				if err != nil && !errors.As(err, &errClientInvalidState) {
					reason = fmt.Sprintf("%s: %s", reason, err.Error())
				} else if res != nil && res.StatusCode != base.StatusOK {
					reason = fmt.Sprintf("%s: RTSP server responded with status code: %d", reason, res.StatusCode)
				}
			}

			if rc.shouldRediscover() {
				// The device we found may be gone for good, so look again rather than retrying
				// the same address forever.
				rc.logger.Warnf("stream unhealthy for %d rounds, re-running UPnP discovery, reason: %s", rc.unhealthyRounds, reason)
				if rc.rediscoverAndReconnect(codecInfo) {
					rc.markFrameReceived()
				}
				continue
			}

			rc.logger.Warnf("stream unhealthy, trying to reconnect to %s, reason: %s", rc.u, reason)
			if err := rc.reconnectClientWithFallbackTransports(codecInfo); err != nil {
				rc.logger.Warnf("cannot reconnect to rtsp server err: %s", err.Error())
			} else {
				rc.logger.Infof("reconnected to rtsp server url: %s", rc.u)
				// Give the new connection a full grace period to start delivering frames.
				rc.markFrameReceived()
			}
		}
	}, rc.activeBackgroundWorkers.Done)
}

// shouldRediscover reports whether the reconnect worker should run UPnP discovery again instead of
// retrying the current address. It does so only for UPNP_DISCOVER cameras that have been unhealthy
// for several rounds, and at most once per minRediscoveryInterval.
func (rc *rtspCamera) shouldRediscover() bool {
	return rc.discover != nil &&
		rc.unhealthyRounds >= rediscoverAfterUnhealthyRounds &&
		time.Since(rc.lastDiscovery) >= minRediscoveryInterval
}

// rediscoverAndReconnect runs discovery and connects to the first candidate that works. The current
// address goes last: it just failed, and a different match is more likely to be the reachable one.
// If no candidate connects, rc.u is left at the address it had before.
func (rc *rtspCamera) rediscoverAndReconnect(codecInfo videoCodec) bool {
	rc.lastDiscovery = time.Now()
	ctx, cancel := context.WithTimeout(rc.cancelCtx, discoveryTimeout)
	candidates, err := rc.discover(ctx)
	cancel()
	if err != nil {
		rc.logger.Warnf("UPnP rediscovery found no camera, will keep retrying %s: %s", rc.u, err)
		return false
	}

	prev := rc.u
	for _, c := range orderCandidates(candidates, prev) {
		if rc.cancelCtx.Err() != nil {
			return false
		}
		rc.setURL(c)
		if err := rc.reconnectClientWithFallbackTransports(codecInfo); err != nil {
			rc.logger.Warnf("cannot connect to discovered camera %s: %s", c, err)
			continue
		}
		if c.Host != prev.Host {
			rc.logger.Infof("switched camera from %s to newly discovered %s", prev, c)
		} else {
			rc.logger.Infof("reconnected to rtsp server url: %s", c)
		}
		return true
	}
	rc.setURL(prev)
	return false
}

// orderCandidates returns candidates with any whose host matches current moved to the end,
// otherwise keeping discovery order.
func orderCandidates(candidates []*base.URL, current *base.URL) []*base.URL {
	ordered := make([]*base.URL, 0, len(candidates))
	var same []*base.URL
	for _, c := range candidates {
		if current != nil && c.Host == current.Host {
			same = append(same, c)
			continue
		}
		ordered = append(ordered, c)
	}
	return append(ordered, same...)
}

// setURL changes the address that reconnectClient connects to.
func (rc *rtspCamera) setURL(u *base.URL) {
	rc.closeMu.Lock()
	rc.u = u
	rc.closeMu.Unlock()
	rc.lossMonitor.setURL(u.CloneWithoutCredentials().String())
}

// lossMonitorBackgroundWorker periodically samples the RTSP client's cumulative RTP stats and
// feeds them to the loss monitor, which logs windowed packet-loss summaries and warnings.
func (rc *rtspCamera) lossMonitorBackgroundWorker() {
	rc.activeBackgroundWorkers.Add(1)
	utils.ManagedGo(func() {
		for utils.SelectContextOrWait(rc.cancelCtx, lossReportIntervalDuration) {
			// closeMu excludes reconnectClient, which replaces the client and mutates its
			// media/format maps while holding the write lock; Stats() itself only reads atomics.
			rc.closeMu.RLock()
			var stats *gortsplib.ClientStats
			if rc.client != nil {
				stats = rc.client.Stats()
			}
			rc.closeMu.RUnlock()
			if stats == nil {
				continue
			}
			rc.lossMonitor.observe(rtpStatsSnapshot{
				packetsReceived: stats.Session.RTPPacketsReceived,
				packetsLost:     stats.Session.RTPPacketsLost,
				packetsInError:  stats.Session.RTPPacketsInError,
				bytesReceived:   stats.Session.BytesReceived,
				jitter:          stats.Session.RTPPacketsJitter,
			})
		}
	}, rc.activeBackgroundWorkers.Done)
}

func (rc *rtspCamera) closeConnection() {
	if rc.client != nil {
		rc.client.Close()
		rc.client = nil
	}
	rc.h264Media = nil
	rc.resetLazyAU([][]byte{})
	rc.currentCodec.Store(0)
	if rc.rawDecoder != nil {
		rc.rawDecoder.close()
		rc.rawDecoder = nil
	}
	rc.videoRequest.stop()
}

// reconnectClientWithFallbackTransports attempts to setup the RTSP client with the given codec
// using the transports specified in the module config. This overrides gortsplib's
// default behavior of trying UDP first.
func (rc *rtspCamera) reconnectClientWithFallbackTransports(codecInfo videoCodec) error {
	// Try to reconnect with each transport in the order defined above.
	// If all attempts fail, return the last error.
	var lastErr error
	for _, transport := range rc.preferredTransports {
		if err := rc.reconnectClient(codecInfo, transport); err != nil {
			rc.logger.Warnf("cannot reconnect to rtsp server using transport %s, err: %s", transport.String(), err.Error())
			lastErr = err
			continue
		}
		rc.logger.Debugf("successfully reconnected to rtsp server url: %s using transport: %s", rc.u, transport.String())
		return nil
	}
	return fmt.Errorf("all attempts to reconnect to rtsp server failed: %w", lastErr)
}

// reconnectClient reconnects the RTSP client to the streaming server by closing the old one and starting a new one.
func (rc *rtspCamera) reconnectClient(codecInfo videoCodec, transport *gortsplib.Transport) error {
	rc.logger.Warnf("reconnectClient called with codec: %s and transport: %s", codecInfo, transport.String())

	rc.closeMu.Lock()
	defer rc.closeMu.Unlock()

	rc.closeConnection()

	// replace the client with a new one, but close it if setup is not successful
	rc.client = &gortsplib.Client{
		Transport: transport,
	}
	// Per-event logs stay at debug; the loss monitor aggregates the same counters (via
	// client.Stats()) into windowed, actionable messages at higher levels.
	rc.client.OnPacketLost = func(err error) {
		rc.logger.Debugf("OnPacketLost: err: %s", err)
	}
	rc.client.OnTransportSwitch = func(err error) {
		// A transport switch changes the meaning of subsequent loss logs, so it is worth an info.
		rc.logger.Infof("OnTransportSwitch: err: %s", err)
	}
	rc.client.OnDecodeError = func(err error) {
		rc.logger.Debugf("OnDecodeError: err: %s", err)
	}

	if err := rc.client.Start(rc.u.Scheme, rc.u.Host); err != nil {
		return fmt.Errorf("when calling RTSP START on Scheme: %s, Host: %s, Error: %w", rc.u.Scheme, rc.u.Host, err)
	}

	var clientSuccessful bool
	defer func() {
		if !clientSuccessful {
			rc.closeConnection()
		}
	}()

	session, _, err := rc.client.Describe(rc.u)
	if err != nil {
		return fmt.Errorf("when calling RTSP DESCRIBE on %s: %w", rc.u, err)
	}
	rc.logger.Debugf("Session media info: %+v", session)
	for _, media := range session.Medias {
		for i, format := range media.Formats {
			rc.logger.Debugf("Media %d format: %s", i+1, format.Codec())
			rc.logger.Debugf("Format clock rate: %d", format.ClockRate())
			rc.logger.Debugf("Format payload type: %d", format.PayloadType())
			rc.logger.Debugf("Format RTPMap: %s", format.RTPMap())
			rc.logger.Debugf("Format FMTP: %+v", format.FMTP())
		}
	}

	if codecInfo == Agnostic {
		codecInfo = rc.getAvailableCodec(session)
	}

	switch codecInfo {
	case H264:
		rc.logger.Info("setting up H264 decoder")
		if err := rc.initH264(session); err != nil {
			return err
		}
	case H265:
		rc.logger.Info("setting up H265 decoder")
		if err := rc.initH265(session); err != nil {
			return err
		}
	case MJPEG:
		rc.logger.Info("setting up MJPEG decoder")
		if err := rc.initMJPEG(session); err != nil {
			return err
		}
	case MPEG4:
		rc.logger.Info("setting up MPEG4 decoder")
		if err := rc.initMPEG4(session); err != nil {
			return err
		}
	case Unknown, Agnostic:
		return fmt.Errorf("codecInfo was '%s' after getting session info. Codec could not be determined", codecInfo.String())
	default:
		return fmt.Errorf("codec not supported: '%s'", codecInfo.String())
	}

	if _, err := rc.client.Play(nil); err != nil {
		return err
	}
	clientSuccessful = true
	rc.currentCodec.Store(int64(codecInfo))
	// The new client's stats counters start at zero, so reset the loss monitor's baseline.
	rc.lossMonitor.setConnection(transport.String())
	// if after reconnecting we no longer support rtp_passthrough
	// terminate all subscription
	// otherwise, let any remaining subscriptions continue
	// NOTE: We should test if subscriptions ALWAY recover after
	// reconnecting. If not, we might want to terminate all subscriptions
	// regardless of whether or not passthrough is supported so that
	// subscribers can request new subscriptions.
	if err := rc.validateSupportsPassthrough(); err != nil {
		rc.unsubscribeAll()
	}
	return nil
}

func (rc *rtspCamera) consumeLazyAU() {
	rc.auMu.Lock()
	defer rc.auMu.Unlock()
	if len(rc.au) > 0 {
		codec := videoCodec(rc.currentCodec.Load())
		switch codec {
		case H264:
			rc.storeH264Frame(rc.au)
		case H265:
			for _, au := range rc.au {
				// h265 AUs are already packed into a single frame
				// before they were added to rc.au
				rc.storeH265Frame(au)
			}
		case Unknown:
		case Agnostic:
		case MJPEG:
		case MPEG4:
			fallthrough
		default:
			rc.logger.Infof("consumeLazyAU: called with unexpected codec: %s, int: %d", codec, codec)
		}

		rc.au = nil
	}
}

func (rc *rtspCamera) resetLazyAU(au [][]byte) {
	rc.auMu.Lock()
	defer rc.auMu.Unlock()
	rc.au = au
}

func (rc *rtspCamera) appendLazyAU(au [][]byte) {
	rc.auMu.Lock()
	defer rc.auMu.Unlock()
	rc.au = append(rc.au, au...)
}

// initH264 initializes the H264 decoder and sets up the client to receive H264 packets.
func (rc *rtspCamera) initH264(session *description.Session) (err error) {
	// setup RTP/H264 -> H264 decoder
	var f *format.H264
	media := session.FindFormat(&f)
	if media == nil {
		rc.logger.Warn("tracks available")
		for _, x := range session.Medias {
			rc.logger.Warnf("\t %v", x)
		}
		return errors.New("h264 track not found")
	}
	rc.h264Media = media

	// setup RTP/H264 -> H264 decoder
	rtpDec, err := f.CreateDecoder()
	if err != nil {
		return fmt.Errorf("creating H264 RTP decoder: %w", err)
	}

	// setup H264 -> raw frames decoder
	rc.rawDecoder, err = newH264Decoder(rc.avFramePool, rc.logger)
	if err != nil {
		return fmt.Errorf("creating H264 raw decoder: %w", err)
	}

	// if SPS and PPS are present into the SDP, send them to the decoder
	initialSPSAndPPS := [][]byte{}
	if f.SPS != nil {
		initialSPSAndPPS = append(initialSPSAndPPS, f.SPS)
		var sps h264.SPS
		if err := sps.Unmarshal(f.SPS); err == nil {
			rc.lossMonitor.setVideoInfo(sps.Width(), sps.Height(), sps.FPS())
		}
	} else {
		rc.logger.Warn("no initial SPS found in H264 format")
	}
	if f.PPS != nil {
		initialSPSAndPPS = append(initialSPSAndPPS, f.PPS)
	} else {
		rc.logger.Warn("no initial PPS found in H264 format")
	}

	var receivedFirstIDR bool
	storeImage := func(au [][]byte) {
		// A full access unit arrived, so the stream is alive. Stamp liveness here on the receive
		// path, before the iframe-only/lazy gates below, so it doesn't depend on decode mode or how
		// often Image() is polled.
		rc.markFrameReceived()
		// NOTE(Nick S): This is duplicating work that the videoStoreMuxer is doing
		// we could probably save a few iterations through au by
		// consolidating that logic
		// it is also potentially not resillient if we never get sps & pps from the SDP
		if !receivedFirstIDR && h264.IDRPresent(au) {
			rc.logger.Debug("adding initial SPS & PPS")
			receivedFirstIDR = true
			au = append(initialSPSAndPPS, au...)
			rc.storeH264Frame(au)
			return
		}

		if rc.iframeOnlyDecode && !h264.IDRPresent(au) {
			return
		}

		if rc.lazyDecode {
			if h264.IDRPresent(au) {
				rc.resetLazyAU(au)
			} else {
				rc.appendLazyAU(au)
			}
		} else {
			rc.storeH264Frame(au)
		}
	}

	var publishToWebRTC func(pkt *rtp.Packet, pts int64)
	if rc.rtpPassthrough {
		fp, err := formatprocessor.New(webRTCPayloadMaxSize, f, true)
		if err != nil {
			return fmt.Errorf("unable to create new h264 rtp formatprocessor: %w", err)
		}

		publishToWebRTC = func(pkt *rtp.Packet, pts int64) {
			ntp := time.Now()
			u, err := fp.ProcessRTPPacket(pkt, ntp, time.Duration(pts), true)
			if err != nil {
				rc.logger.Debug(err.Error())
				return
			}
			rc.subsMu.RLock()
			defer rc.subsMu.RUnlock()
			if len(rc.bufAndCBByID) == 0 {
				return
			}

			// Publish the newly received packet Unit to all subscribers
			for _, bufAndCB := range rc.bufAndCBByID {
				if err := bufAndCB.buf.Publish(func() { bufAndCB.cb(u) }); err != nil {
					rc.logger.Debugf("RTP packet dropped due to %s", err.Error())
				}
			}
		}
	}

	params := [][]byte{f.SPS, f.PPS}

	onPacketRTP := wrapWithMarkerFromTimestamp(func(pkt *rtp.Packet) {
		pts, ok := rc.client.PacketPTS2(media, pkt)
		if !ok {
			rc.logger.Debug("no pts found for packet")
			return
		}
		if publishToWebRTC != nil {
			publishToWebRTC(pkt, pts)
		}
		au, err := rtpDec.Decode(pkt)
		if err != nil {
			if !errors.Is(err, rtph264.ErrNonStartingPacketAndNoPrevious) && !errors.Is(err, rtph264.ErrMorePacketsNeeded) {
				rc.logger.Debugf("error decoding(1) h264 rtsp stream %v", err)
			}
			return
		}
		au = dropEmptyNALUs(au)
		if len(au) == 0 {
			rc.logger.Debug("h264 access unit contained only empty NALUs, skipping")
			return
		}
		storeImage(au)
		rc.videoRequest.write(videostore.CodecTypeH264, params, au, pts)
	})

	_, err = rc.client.Setup(session.BaseURL, media, 0, 0)
	if err != nil {
		return fmt.Errorf("when calling RTSP Setup on %s for H264: %w", session.BaseURL, err)
	}

	rc.client.OnPacketRTP(media, f, onPacketRTP)

	return nil
}

var codecToCodecType = map[videoCodec]videostore.CodecType{
	H264: videostore.CodecTypeH264,
	H265: videostore.CodecTypeH264,
}

func (rc *rtspCamera) RequestVideo(mux registry.Mux, codecCandiates []videostore.CodecType) (context.Context, error) {
	currentCodec := codecToCodecType[videoCodec(rc.currentCodec.Load())]
	if !slices.Contains(codecCandiates, currentCodec) {
		return nil, registry.ErrUnsupported
	}
	return rc.videoRequest.newRequest(mux)
}

func (rc *rtspCamera) CancelRequest(mux registry.Mux) error {
	return rc.videoRequest.cancelRequest(mux)
}

// initH265 initializes the H265 decoder and sets up the client to receive H265 packets.
func (rc *rtspCamera) initH265(session *description.Session) (err error) {
	if rc.rtpPassthrough {
		rc.logger.Warn("rtp_passthrough is only supported for H264 codec. rtp_passthrough features disabled due to H265 RTSP track")
	}

	var f *format.H265
	media := session.FindFormat(&f)
	if media == nil {
		rc.logger.Warn("tracks available")
		for _, x := range session.Medias {
			rc.logger.Warnf("\t %v", x)
		}
		return errors.New("h265 track not found")
	}

	rtpDec, err := f.CreateDecoder()
	if err != nil {
		return fmt.Errorf("creating H265 RTP decoder: %w", err)
	}

	rc.rawDecoder, err = newH265Decoder(rc.avFramePool, rc.logger)
	if err != nil {
		return fmt.Errorf("creating H265 raw decoder: %w", err)
	}

	// For H.265, handle VPS, SPS, and PPS
	if f.VPS != nil {
		if _, err := rc.rawDecoder.decode(f.VPS); err != nil {
			rc.logger.Debugf("failed to decode vps from SDP: %#v", f.VPS)
		}
	} else {
		rc.logger.Warn("no VPS found in H265 format")
	}

	if f.SPS != nil {
		if _, err := rc.rawDecoder.decode(f.SPS); err != nil {
			rc.logger.Debugf("failed to decode sps from SDP: %#v", f.SPS)
		}
		var sps h265.SPS
		if err := sps.Unmarshal(f.SPS); err == nil {
			rc.lossMonitor.setVideoInfo(sps.Width(), sps.Height(), sps.FPS())
		}
	} else {
		rc.logger.Warn("no SPS found in H265 format")
	}

	if f.PPS != nil {
		if _, err := rc.rawDecoder.decode(f.PPS); err != nil {
			rc.logger.Debugf("failed to decode pps from SDP: %#v", f.PPS)
		}
	} else {
		rc.logger.Warn("no PPS found in H265 format")
	}

	storeImage := func(au [][]byte) {
		// Stamp liveness on the receive path, before any gating (see H264 storeImage).
		rc.markFrameReceived()
		if rc.iframeOnlyDecode && !h265.IsRandomAccess(au) {
			return
		}
		packedAU := packH265AUIntoNALU(au, rc.logger)
		if rc.lazyDecode {
			if h265.IsRandomAccess(au) {
				rc.resetLazyAU([][]byte{packedAU})
			} else {
				rc.appendLazyAU([][]byte{packedAU})
			}
		} else {
			rc.storeH265Frame(packedAU)
		}
	}

	params := [][]byte{f.VPS, f.SPS, f.PPS}

	onPacketRTP := wrapWithMarkerFromTimestamp(func(pkt *rtp.Packet) {
		pts, ok := rc.client.PacketPTS2(media, pkt)
		if !ok {
			rc.logger.Debug("no pts found for packet")
			return
		}
		au, err := rtpDec.Decode(pkt)
		if err != nil {
			if !errors.Is(err, rtph265.ErrNonStartingPacketAndNoPrevious) && !errors.Is(err, rtph265.ErrMorePacketsNeeded) {
				rc.logger.Debugw("error decoding(1) h265 rtsp stream", "err", err.Error())
			}
			return
		}
		au = dropEmptyNALUs(au)
		if len(au) == 0 {
			rc.logger.Debug("h265 access unit contained only empty NALUs, skipping")
			return
		}
		storeImage(au)
		rc.videoRequest.write(videostore.CodecTypeH265, params, au, pts)
	})

	_, err = rc.client.Setup(session.BaseURL, media, 0, 0)
	if err != nil {
		return fmt.Errorf("when calling RTSP Setup on %s for H265: %w", session.BaseURL, err)
	}

	// On packet retreival, turn it into an image, and store it in shared memory
	rc.client.OnPacketRTP(media, f, onPacketRTP)

	return nil
}

// dropEmptyNALUs removes zero-length NALUs from a depacketized access unit. They occur on real
// streams, and downstream code (h265.IsRandomAccess in mediacommon, the video-store mux) indexes
// nalu[0] directly. The input is returned untouched when there is nothing to drop.
func dropEmptyNALUs(au [][]byte) [][]byte {
	hasEmpty := false
	for _, nalu := range au {
		if len(nalu) == 0 {
			hasEmpty = true
			break
		}
	}
	if !hasEmpty {
		return au
	}
	filtered := make([][]byte, 0, len(au))
	for _, nalu := range au {
		if len(nalu) != 0 {
			filtered = append(filtered, nalu)
		}
	}
	return filtered
}

func packH265AUIntoNALU(au [][]byte, logger logging.Logger) []byte {
	// If the AU has more than one NALU, compact them into a single payload with NALUs separated
	// in AnnexB format. This is necessary because the H.265 decoder expects all NALUs for a frame
	// to be in a single payload rather than chunked across multiple decode calls.
	packedNALU := []byte{}
	firstNALU := true
	for _, nalu := range au {
		if len(nalu) == 0 {
			logger.Warn("empty NALU found in H265 AU, skipping NALU")
			continue
		}
		// Add start code prefix to all NALUs except the first non-empty one.
		if !firstNALU {
			packedNALU = append(packedNALU, H2645StartCode()...)
		}
		packedNALU = append(packedNALU, nalu...)
		firstNALU = false
	}
	return packedNALU
}

func (rc *rtspCamera) storeH265Frame(nalu []byte) {
	if len(nalu) == 0 {
		rc.logger.Warn("no NALUs found in H265 AU, skipping packet")
		return
	}

	frame, err := rc.rawDecoder.decode(nalu)
	if err != nil {
		rc.logger.Debugw("error decoding(2) h265 rtsp stream", "err", err.Error())
		return
	}

	if frame != nil {
		rc.handleLatestFrame(frame)
	}
}

// initMJPEG initializes the MJPEG decoder and sets up the client to receive JPEG frames.
func (rc *rtspCamera) initMJPEG(session *description.Session) error {
	if rc.rtpPassthrough {
		rc.logger.Warn("rtp_passthrough is only supported for H264 codec. rtp_passthrough features disabled due to MJPEG RTSP track")
	}

	if rc.lazyDecode {
		rc.logger.Warn("lazy_decode is currently only supported for H264 and H265 codecs. lazy_decode features disabled due to MJPEG RTSP track")
	}

	if rc.iframeOnlyDecode {
		rc.logger.Warn("i_frame_only_decode is currently only supported for H264 and H265 codecs. " +
			"lazy_decode features disabled due to MJPEG RTSP track")
	}
	if rc.videoRequest.active() {
		rc.logger.Warn("video-store is currently only supported for H264 and H265 codecs. " +
			"unable to store video due to MJPEG RTSP track")
	}

	var f *format.MJPEG
	media := session.FindFormat(&f)
	if media == nil {
		rc.logger.Warn("tracks available")
		for _, x := range session.Medias {
			rc.logger.Warnf("\t %v", x)
		}
		return errors.New("MJPEG track not found")
	}

	mjpegDecoder, err := f.CreateDecoder()
	if err != nil {
		return fmt.Errorf("creating MJPEG RTP decoder: %w", err)
	}

	_, err = rc.client.Setup(session.BaseURL, media, 0, 0)
	if err != nil {
		return fmt.Errorf("when calling RTSP Setup on %s for MJPEG: %w", session.BaseURL, err)
	}

	rc.client.OnPacketRTP(media, f, func(pkt *rtp.Packet) {
		frame, err := mjpegDecoder.Decode(pkt)
		if err != nil {
			return
		}

		rc.latestMJPEGBytes.Store(&frame)
		rc.markFrameReceived()
	})

	return nil
}

// getMPEG4FromGeneric attempts to find an MPEG4 format from generic format(s) in the session that can be converted to MPEG4.
// Returns the format and media if found.
func getMPEG4FromGeneric(session *description.Session) (*format.MPEG4Video, *description.Media, error) {
	for _, media := range session.Medias {
		for _, f := range media.Formats {
			generic, ok := f.(*format.Generic)
			if !ok {
				continue
			}

			if !strings.HasPrefix(strings.ToUpper(generic.RTPMap()), "MP4V-ES/") {
				continue
			}

			mpeg4 := &format.MPEG4Video{
				PayloadTyp:     generic.PayloadType(),
				ProfileLevelID: defaultMPEG4ProfileLevelID,
			}

			fmtp := generic.FMTP()
			if fmtp == nil {
				return mpeg4, media, nil
			}

			if config, ok := fmtp["config"]; ok {
				configBytes, err := hex.DecodeString(config)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to decode MPEG4 config: %w", err)
				}
				mpeg4.Config = configBytes
			}

			if profileID, ok := fmtp["profile-level-id"]; ok {
				id, err := strconv.Atoi(profileID)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to parse profile-level-id: %w", err)
				}
				mpeg4.ProfileLevelID = id
			}

			return mpeg4, media, nil
		}
	}
	return nil, nil, nil
}

// initMPEG4 initializes the MPEG4 decoder and sets up the client to receive MPEG4 packets.
func (rc *rtspCamera) initMPEG4(session *description.Session) error {
	if rc.rtpPassthrough {
		rc.logger.Warn("rtp_passthrough is only supported for H264 codec. rtp_passthrough features disabled due to MPEG4 RTSP track")
	}

	if rc.lazyDecode {
		rc.logger.Warn("lazy_decode is currently only supported for H264 and H265 codecs. lazy_decode features disabled due to MPEG4 RTSP track")
	}

	if rc.iframeOnlyDecode {
		rc.logger.Warn("i_frame_only_decode is currently only supported for H264 and H265 codecs. " +
			"lazy_decode features disabled due to MPEG4 RTSP track")
	}

	if rc.videoRequest.active() {
		rc.logger.Warn("video-store is currently only supported for H264 and H265 codecs. " +
			"unable to store video due to MPEG4 RTSP track")
	}

	var f *format.MPEG4Video
	media := session.FindFormat(&f)
	var err error
	if media == nil {
		// If direct MPEG4 format not found, try to find it in generic formats
		f, media, err = getMPEG4FromGeneric(session)
		if err != nil {
			return fmt.Errorf("error finding MPEG4 track: %w", err)
		}
		if media == nil {
			for _, x := range session.Medias {
				rc.logger.Debugf("\t %v", x)
			}
			return errors.New("MPEG4 track not found")
		}
	}

	mpeg4Decoder, err := f.CreateDecoder()
	if err != nil {
		return fmt.Errorf("creating MPEG4 RTP decoder: %w", err)
	}

	// Initialize the rawDecoder with MPEG4 config data
	if f.Config != nil {
		// Prepend MPEG4 Visual Object Sequence (VOS) and Video Object (VO) start codes
		vosStart := []byte{0x00, 0x00, 0x01, 0xB0}
		voStart := []byte{0x00, 0x00, 0x01, 0xB5}
		extraData := append(vosStart, voStart...)
		extraData = append(extraData, f.Config...)

		rc.rawDecoder, err = newMPEG4Decoder(rc.avFramePool, rc.logger, extraData)
		if err != nil {
			return fmt.Errorf("creating MPEG4 raw decoder: %w", err)
		}
	} else {
		rc.rawDecoder, err = newMPEG4Decoder(rc.avFramePool, rc.logger, nil)
		if err != nil {
			return fmt.Errorf("creating MPEG4 raw decoder: %w", err)
		}
	}

	_, err = rc.client.Setup(session.BaseURL, media, 0, 0)
	if err != nil {
		return fmt.Errorf("when calling RTSP Setup on %s for MPEG4: %w", session.BaseURL, err)
	}

	rc.client.OnPacketRTP(media, f, func(pkt *rtp.Packet) {
		frame, err := mpeg4Decoder.Decode(pkt)
		if err != nil {
			return
		}

		if frame != nil {
			// A frame arrived, so the stream is alive. Stamp liveness on the receive path (see
			// H264 storeImage).
			rc.markFrameReceived()
			if decodedFrame, err := rc.rawDecoder.decode(frame); err == nil && decodedFrame != nil {
				rc.handleLatestFrame(decodedFrame)
			}
		}
	})

	return nil
}

// SubscribeRTP registers the PacketCallback which will be called when there are new packets.
// NOTE: Packets may be dropped before calling packetsCB if the rate new packets are received by
// the rtppassthrough.Source is greater than the rate the subscriber consumes them.
func (rc *rtspCamera) SubscribeRTP(
	_ context.Context,
	bufferSize int,
	packetsCB rtppassthrough.PacketCallback,
) (rtppassthrough.Subscription, error) {
	if err := rc.validateSupportsPassthrough(); err != nil {
		rc.logger.Debug(err.Error())
		return rtppassthrough.NilSubscription, ErrH264PassthroughNotEnabled
	}

	sub, buf, err := rtppassthrough.NewSubscription(bufferSize)
	if err != nil {
		return rtppassthrough.NilSubscription, err
	}
	g := rutils.NewGuard(func() {
		buf.Close()
	})
	defer g.OnFail()

	webrtcPayloadMaxSize := 1188 // 1200 - 12 (RTP header)
	encoder := &rtph264.Encoder{
		PayloadType:    defaultPayloadType,
		PayloadMaxSize: webrtcPayloadMaxSize,
	}

	if err := encoder.Init(); err != nil {
		return rtppassthrough.NilSubscription, err
	}

	subscribeTime := time.Now()
	var gotFirstIDR bool
	var firstReceived bool
	var lastPTS time.Duration
	// OnPacketRTP will call this unitSubscriberFunc for all subscribers.
	// unitSubscriberFunc will then convert the Unit into a slice of
	// WebRTC compliant RTP packets & call packetsCB, which will
	// allow the caller of SubscribeRTP to handle the packets.
	// This is intended to free the SubscribeRTP caller from needing
	// to care about how to transform RTSP compliant RTP packets into
	// WebRTC compliant RTP packets.
	// Inspired by https://github.com/bluenviron/mediamtx/blob/main/internal/servers/webrtc/session.go#L185
	unitSubscriberFunc := func(u formatprocessor.Unit) {
		if err := rc.rtpPassthroughCtx.Err(); err != nil {
			return
		}

		tunit, ok := u.(*formatprocessor.H264)
		if !ok {
			err := errors.New("(*unit.H264) type conversion error")
			rc.logger.Error(err.Error())
			rc.rtpPassthroughCancelCauseFn(err)

			// unsubscribeAll() needs to be run in another goroutine as it will call Close() on sub which
			// will try to take a lock which has already been taken while unitSubscriberFunc is executing
			rc.activeBackgroundWorkers.Add(1)
			utils.ManagedGo(rc.unsubscribeAll, rc.activeBackgroundWorkers.Done)
			return
		}

		// If we have no AUs we can't encode packets.
		if tunit.AU == nil {
			return
		}

		if !gotFirstIDR && h264.IDRPresent(tunit.AU) {
			gotFirstIDR = true
			rc.logger.Infow("post-RTCP-FIR: first IDR frame received after SubscribeRTP", "elapsed", time.Since(subscribeTime).String())
		}

		if !firstReceived {
			firstReceived = true
		} else if tunit.PTS < lastPTS {
			err := errors.New("WebRTC doesn't support H264 streams with B-frames")
			rc.logger.Error(err.Error())
			rc.rtpPassthroughCancelCauseFn(err)

			// unsubscribeAll() needs to be run in another goroutine as unsubscribeAll() will call Close() on sub which
			// will try to take a lock which has already been taken while unitSubscriberFunc is executing
			rc.activeBackgroundWorkers.Add(1)
			utils.ManagedGo(rc.unsubscribeAll, rc.activeBackgroundWorkers.Done)
			return
		}
		lastPTS = tunit.PTS

		pkts, err := encoder.Encode(tunit.AU)
		if err != nil {
			// If there is an Encode error we just drop the packets.
			return
		}

		if len(pkts) == 0 {
			// If no packets can be encoded from the AU, there is no need to call the subscriber's callback.
			return
		}

		for _, pkt := range pkts {
			pkt.Timestamp += tunit.RTPPackets[0].Timestamp
		}

		packetsCB(pkts)
	}

	rc.subsMu.Lock()
	rc.bufAndCBByID[sub.ID] = bufAndCB{
		cb:  unitSubscriberFunc,
		buf: buf,
	}
	buf.Start()
	g.Success()
	rc.subsMu.Unlock()

	// Send an RTCP FIR to request an IDR keyframe from the camera so the new subscriber
	// receives a decodable frame immediately. This is best-effort: if the camera ignores FIR
	// or the client is mid-reconnect, the subscriber will receive an IDR naturally.
	rc.closeMu.RLock()
	client := rc.client
	media := rc.h264Media
	rc.closeMu.RUnlock()

	if client != nil && media != nil {
		if err := client.WritePacketRTCP(media, &rtcp.FullIntraRequest{
			//nolint:gosec // FIR seq is uint8 per RFC 5104; wrapping at 256 is intentional.
			FIR: []rtcp.FIREntry{{SequenceNumber: uint8(rc.firSeqNum.Add(1))}},
		}); err != nil {
			rc.logger.Debugw("failed to send RTCP FIR on subscribe", "err", err)
		}
	}
	return sub, nil
}

// Unsubscribe deregisters the Subscription's callback.
func (rc *rtspCamera) Unsubscribe(_ context.Context, id rtppassthrough.SubscriptionID) error {
	rc.subsMu.Lock()
	defer rc.subsMu.Unlock()
	bufAndCB, ok := rc.bufAndCBByID[id]
	if !ok {
		return errors.New("id not found")
	}
	delete(rc.bufAndCBByID, id)
	bufAndCB.buf.Close()
	return nil
}

// NewRTSPCamera creates a new rtsp camera from the config, that has to have a viamrtsp.Config.
func NewRTSPCamera(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (camera.Camera, error) {
	newConf, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		logger.Error(err.Error())
		return nil, err
	}
	candidates, err := newConf.resolveAddress(ctx, logger)
	if err != nil {
		logger.Error(err.Error())
		return nil, err
	}
	u := candidates[0]

	var preferredTransports []*gortsplib.Transport
	tcp := gortsplib.TransportTCP
	udp := gortsplib.TransportUDP
	udpm := gortsplib.TransportUDPMulticast
	if len(newConf.Transports) > 0 {
		for _, t := range newConf.Transports {
			switch strings.ToLower(t) {
			case transportTCP:
				preferredTransports = append(preferredTransports, &tcp)
			case transportUDP:
				preferredTransports = append(preferredTransports, &udp)
			case transportUDPMulticast:
				preferredTransports = append(preferredTransports, &udpm)
			default:
				return nil, fmt.Errorf("invalid transport '%s', allowed values are: tcp, udp, udp-multicast", t)
			}
		}
		logger.Debug("using transports specified in config:", newConf.Transports)
	} else {
		logger.Debug("no transports specified in config, defaulting to TCP")
		preferredTransports = []*gortsplib.Transport{&tcp}
	}

	if newConf.DiscoveryDep != "" {
		// Some camera configs may rely on an mDNS server running that is managed by the (viamrtsp)
		// discovery service.
		_, err := discovery.FromProvider(deps, newConf.DiscoveryDep)
		if err != nil {
			logger.Warn("Error finding discovery service dependency:", err)
		}
	}

	framePool := newFramePool(initialFramePoolSize, logger)

	mimeHandler := newMimeHandler(logger)

	rtpPassthrough := true
	if newConf.RTPPassthrough != nil {
		rtpPassthrough = *newConf.RTPPassthrough
	}

	rtpPassthroughCtx, rtpPassthroughCancelCauseFn := context.WithCancelCause(context.Background())
	cancelCtx, cancel := context.WithCancel(context.Background())
	lm := &lossMonitor{
		logger: logger,
		name:   conf.ResourceName().ShortName(),
		url:    u.CloneWithoutCredentials().String(),
	}
	// Config-provided resolution and frame rate are fallbacks; SPS values from the SDP
	// overwrite them once a codec is set up.
	if newConf.Resolution != nil {
		lm.width = newConf.Resolution.Width
		lm.height = newConf.Resolution.Height
	}
	if newConf.FrameRate > 0 {
		lm.fps = float64(newConf.FrameRate)
	}
	rc := &rtspCamera{
		model:                       conf.Model,
		lazyDecode:                  newConf.LazyDecode,
		iframeOnlyDecode:            newConf.IframeOnlyDecode,
		u:                           u,
		Named:                       conf.ResourceName().AsNamed(),
		preferredTransports:         preferredTransports,
		rtpPassthrough:              rtpPassthrough,
		videoRequest:                &videoRequest{logger: logger},
		bufAndCBByID:                make(map[rtppassthrough.SubscriptionID]bufAndCB),
		rtpPassthroughCtx:           rtpPassthroughCtx,
		rtpPassthroughCancelCauseFn: rtpPassthroughCancelCauseFn,
		avFramePool:                 framePool,
		mimeHandler:                 mimeHandler,
		cancelCtx:                   cancelCtx,
		cancelFunc:                  cancel,
		logger:                      logger,
		lossMonitor:                 lm,
	}
	if newConf.usesUPNPDiscovery() {
		rc.discover = newDiscoverFunc(newConf, logger)
		// Discovery ran just now; don't run it again the moment the stream first hiccups.
		rc.lastDiscovery = time.Now()
	}
	codecInfo, err := modelToCodec(conf.Model)
	if err != nil {
		logger.Error(err.Error())
		return nil, err
	}

	if err := registry.Global.Add(rc.Name().String(), rc); err != nil {
		return nil, err
	}
	guard := rutils.NewGuard(func() {
		if err := registry.Global.Remove(rc.Name().String()); err != nil {
			rc.logger.Errorf("error removing camera: %s", err.Error())
		}
	})
	defer guard.OnFail()

	// Several devices can match a UPnP query and not all may be reachable, so try each in turn.
	for i, c := range candidates {
		rc.setURL(c)
		err = rc.reconnectClientWithFallbackTransports(codecInfo)
		if err == nil {
			break
		}
		if i < len(candidates)-1 {
			logger.Warnf("cannot connect to %s, trying next discovered camera: %s", c, err)
		}
	}
	if err != nil {
		logger.Error(err.Error())
		return nil, err
	}
	// Start the liveness clock so the first connection gets a full grace period before the worker
	// or Image() call it stale.
	rc.markFrameReceived()

	rc.clientReconnectBackgroundWorker(codecInfo)
	rc.lossMonitorBackgroundWorker()
	guard.Success()
	return rc, nil
}

func (rc *rtspCamera) unsubscribeAll() {
	rc.subsMu.Lock()
	defer rc.subsMu.Unlock()
	for id, bufAndCB := range rc.bufAndCBByID {
		delete(rc.bufAndCBByID, id)
		bufAndCB.buf.Close()
	}
}

func (rc *rtspCamera) validateSupportsPassthrough() error {
	if !rc.rtpPassthrough {
		return errors.New("rtp_passthrough not enabled in config")
	}
	modelSupportsPassthrough := rc.model == ModelAgnostic || rc.model == ModelH264
	if !modelSupportsPassthrough {
		return fmt.Errorf("model %s does not support rtp_passthrough", rc.model.Name)
	}

	currentCodec := videoCodec(rc.currentCodec.Load())
	if currentCodec != H264 {
		return fmt.Errorf("rtp_passthrough only supported for H264 codec, current codec is: %s", currentCodec)
	}

	if err := context.Cause(rc.rtpPassthroughCtx); err != nil {
		return fmt.Errorf("rtp_passthrough was determined to not be supported at runtime due to %w", err)
	}

	return nil
}

func modelToCodec(model resource.Model) (videoCodec, error) {
	switch model {
	case ModelAgnostic:
		return Agnostic, nil
	case ModelH264:
		return H264, nil
	case ModelH265:
		return H265, nil
	case ModelMJPEG:
		return MJPEG, nil
	case ModelMPEG4:
		return MPEG4, nil
	default:
		return Unknown, fmt.Errorf("model '%s' has unspecified codec handling", model.Name)
	}
}

// getAvailableCodec determines the first supported codec from a session's SDP data
// returning Unknown if none are found.
func (rc *rtspCamera) getAvailableCodec(session *description.Session) videoCodec {
	var h264 *format.H264
	var h265 *format.H265
	var mjpeg *format.MJPEG
	var mpeg4 *format.MPEG4Video
	// List of formats/codecs in priority order
	codecFormats := []codecFormat{
		{&h264, H264},
		{&h265, H265},
		{&mjpeg, MJPEG},
		{&mpeg4, MPEG4}, // MPEG4 video can be encoded in multiple RTP payload formats:
		// 1. MP4V-ES
		// 2. Generic RTP payload format
		// So we handle it separately from other codecs
	}

	for _, codecFormat := range codecFormats {
		// For all codecs, check if the format exists directly in the session
		if media := session.FindFormat(codecFormat.formatPointer); media != nil {
			return codecFormat.codec
		}

		if codecFormat.codec == MPEG4 {
			mpeg4, _, err := getMPEG4FromGeneric(session)
			switch {
			case err != nil:
				// We eat the error here because an error parsing MPEG4 format details
				// shouldn't prevent us from checking other codecs.
				rc.logger.Debugf("error checking for MPEG4 format: %v", err)
			case mpeg4 != nil:
				return MPEG4
			}
		}
	}

	return Unknown
}

func (rc *rtspCamera) storeH264Frame(au [][]byte) {
	naluIndex := 0
	for naluIndex < len(au) {
		nalu := au[naluIndex]
		if isCompactableH264(nalu) {
			// if the NALU is a compactable type, compact it, feed it into the decoder & skip
			// the NALUs that were compacted.
			// We do this so that the libav functions the decoder uses under the hood don't log
			// spam error messages (which happens when it is fed SPS or PPS without an IDR
			nalu, nalusCompacted := compactH264SPSAndPPSAndIDR(au[naluIndex:])
			if err := rc.decodeAndStore(nalu); err != nil {
				rc.logger.Debugf("error decoding(2) h264 rtsp stream  %s", err.Error())
				return
			}
			naluIndex += nalusCompacted
			continue
		}

		// otherwise feed in each non compactable NALU into the decoder
		if err := rc.decodeAndStore(nalu); err != nil {
			rc.logger.Debugf("error decoding(2) h264 rtsp stream  %s", err.Error())
			return
		}
		naluIndex++
	}
}

func compactH264SPSAndPPSAndIDR(au [][]byte) ([]byte, int) {
	compactedNALU, numCompacted := []byte{}, 0
	for _, nalu := range au {
		if !isCompactableH264(nalu) {
			// return once we hit a non SPS, PPS or IDR message
			return compactedNALU, numCompacted
		}
		// If this is the first iteration, don't add the start code
		// as the first nalu has not been written yet
		if len(compactedNALU) > 0 {
			startCode := H2645StartCode()
			compactedNALU = append(compactedNALU, startCode...)
		}
		compactedNALU = append(compactedNALU, nalu...)
		numCompacted++
	}
	return compactedNALU, numCompacted
}

// H2645StartCode is the start code byte sequence for H264/H265 NALs.
func H2645StartCode() []byte {
	return []uint8{0x00, 0x00, 0x00, 0x01}
}

func (rc *rtspCamera) decodeAndStore(nalu []byte) error {
	frame, err := rc.rawDecoder.decode(nalu)
	recoverableErr := &recoverableError{}
	if errors.As(err, &recoverableErr) {
		return nil
	}
	if err != nil {
		return err
	}
	if frame != nil {
		rc.handleLatestFrame(frame)
	}
	return nil
}

// handleLatestFrame sets the new latest frame, and cleans up
// the previous frame by trying to put it back in the pool. It might not make
// it back into the pool immediately or at all depending on its state.
func (rc *rtspCamera) handleLatestFrame(newFrame *avFrameWrapper) {
	rc.latestFrameMu.Lock()
	defer rc.latestFrameMu.Unlock()

	prevFrame := rc.latestFrame
	if prevFrame != nil {
		if refCount := prevFrame.decrementRefs(); refCount == 0 {
			rc.avFramePool.put(prevFrame)
		}
	}
	newFrame.incrementRefs()
	rc.latestFrame = newFrame
	rc.latestFrameCache = cache{}
}

// markFrameReceived stamps the liveness timestamp used by the reconnect worker and Image().
func (rc *rtspCamera) markFrameReceived() {
	rc.lastFrameTime.Store(time.Now().UnixNano())
}

// timeSinceLastFrame reports how long it has been since the last frame was received.
func (rc *rtspCamera) timeSinceLastFrame() time.Duration {
	return time.Since(time.Unix(0, rc.lastFrameTime.Load()))
}

func naluType(nalu []byte) h264.NALUType {
	return h264.NALUType(nalu[0] & h264NALUTypeMask)
}

func isCompactableH264(nalu []byte) bool {
	typ := naluType(nalu)
	return typ == h264.NALUTypeSPS || typ == h264.NALUTypePPS || typ == h264.NALUTypeIDR
}

// Image returns the latest frame as JPEG bytes.
func (rc *rtspCamera) Image(_ context.Context, mimeType string, _ map[string]interface{}) ([]byte, string, error) {
	rc.closeMu.RLock()
	defer rc.closeMu.RUnlock()
	start := time.Now()
	defer func() {
		rc.logger.Debugf("codec: %s, lazy: %t, iframe_only: %t, time: %s",
			videoCodec(rc.currentCodec.Load()), rc.lazyDecode, rc.iframeOnlyDecode, time.Since(start))
	}()
	if err := rc.cancelCtx.Err(); err != nil {
		return nil, "", err
	}
	if since := rc.timeSinceLastFrame(); since > noFrameTimeout {
		err := fmt.Errorf("camera is not streaming, no frame received in %s", since.Round(time.Millisecond))
		rc.logger.Error(err.Error())
		return nil, "", err
	}
	if videoCodec(rc.currentCodec.Load()) == MJPEG {
		mjpegBytes := rc.latestMJPEGBytes.Load()
		if mjpegBytes == nil {
			return nil, "", errors.New("no frame yet")
		}
		return *mjpegBytes, rutils.MimeTypeJPEG, nil
	}
	return rc.getAndConvertFrame(mimeType)
}

func (rc *rtspCamera) getAndConvertFrame(mimeType string) ([]byte, string, error) {
	rc.consumeLazyAU()
	rc.latestFrameMu.Lock()
	defer rc.latestFrameMu.Unlock()
	if rc.latestFrame == nil {
		return nil, "", errors.New("no frame yet")
	}
	currentFrame := rc.latestFrame
	currentFrame.incrementRefs()
	var bytes []byte
	var responseMimeType string
	var err error
	if rc.latestFrameCache.bytes != nil && rc.latestFrameCache.mimeType == mimeType {
		if refCount := currentFrame.decrementRefs(); refCount == 0 {
			rc.avFramePool.put(currentFrame)
		}
		return rc.latestFrameCache.bytes, rc.latestFrameCache.responseMimeType, nil
	}

	switch mimeType {
	case rutils.MimeTypeJPEG, rutils.MimeTypeJPEG + "+" + rutils.MimeTypeSuffixLazy:
		bytes, responseMimeType, err = rc.mimeHandler.convertJPEG(currentFrame.frame)
	case mimeTypeYUYV, mimeTypeYUYV + "+" + rutils.MimeTypeSuffixLazy:
		bytes, responseMimeType, err = rc.mimeHandler.convertYUYV(currentFrame.frame)
	case rutils.MimeTypeRawRGBA, rutils.MimeTypeRawRGBA + "+" + rutils.MimeTypeSuffixLazy:
		bytes, responseMimeType, err = rc.mimeHandler.convertRGBA(currentFrame.frame)
	default:
		rc.logger.Debugf("unsupported mime type: %s, defaulting to JPEG", mimeType)
		bytes, responseMimeType, err = rc.mimeHandler.convertJPEG(currentFrame.frame)
	}
	if refCount := currentFrame.decrementRefs(); refCount == 0 {
		rc.avFramePool.put(currentFrame)
	}
	if err != nil {
		return nil, "", err
	}
	rc.latestFrameCache = cache{
		mimeType:         mimeType,
		bytes:            bytes,
		responseMimeType: responseMimeType,
	}
	return bytes, responseMimeType, err
}

func (rc *rtspCamera) Properties(_ context.Context) (camera.Properties, error) {
	return camera.Properties{
		SupportsPCD: false,
		MimeTypes:   []string{rutils.MimeTypeJPEG},
	}, nil
}

// Images returns the latest frame as a named image as jpeg bytes.
func (rc *rtspCamera) Images(
	ctx context.Context,
	_ []string,
	_ map[string]interface{},
) ([]camera.NamedImage, resource.ResponseMetadata, error) {
	imgBytes, mimeType, err := rc.Image(ctx, rutils.MimeTypeJPEG, nil)
	if err != nil {
		return nil, resource.ResponseMetadata{}, err
	}

	namedImage, err := camera.NamedImageFromBytes(imgBytes, "", mimeType, data.Annotations{})
	if err != nil {
		return nil, resource.ResponseMetadata{}, err
	}

	return []camera.NamedImage{
		namedImage,
	}, resource.ResponseMetadata{CapturedAt: time.Now()}, nil
}

func (rc *rtspCamera) Geometries(_ context.Context, _ map[string]interface{}) ([]spatialmath.Geometry, error) {
	return nil, errors.New("not implemented")
}

func (rc *rtspCamera) NextPointCloud(_ context.Context, _ map[string]interface{}) (pointcloud.PointCloud, error) {
	return nil, errors.New("not implemented")
}

func (rc *rtspCamera) DoCommand(_ context.Context, _ map[string]interface{}) (map[string]interface{}, error) {
	return nil, errors.New("not implemented")
}

// wrapWithMarkerFromTimestamp wraps an RTP packet handler to force the marker bit
// when the RTP timestamp changes. Some cameras (e.g. GStreamer-based) never set
// the marker bit, causing gortsplib to buffer NALUs indefinitely. Timestamp
// changes indicate a new access unit, so we mark the previous packet as complete.
func wrapWithMarkerFromTimestamp(handler func(pkt *rtp.Packet)) func(pkt *rtp.Packet) {
	var pendingPkt *rtp.Packet
	return func(pkt *rtp.Packet) {
		if pendingPkt != nil {
			if pkt.Timestamp != pendingPkt.Timestamp {
				pendingPkt.Marker = true
			}
			handler(pendingPkt)
		}
		pendingPkt = pkt
	}
}
