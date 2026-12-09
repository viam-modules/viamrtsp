// Package videostore stores video and allows it to be queried
package videostore

import (
	"context"
	"encoding/base64"
	"errors"
	"path/filepath"
	"time"

	vscamera "github.com/viam-modules/video-store/model/camera"
	"github.com/viam-modules/video-store/videostore"
	vsutils "github.com/viam-modules/video-store/videostore/utils"
	"go.viam.com/rdk/components/camera"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/video"
	"go.viam.com/utils"
)

const (
	maxGRPCSize         = 1024 * 1024 * 32 // bytes
	defaultFramerate    = 20               // frames per second
	defaultVideoBitrate = 1000000
	defaultVideoPreset  = "ultrafast"
)

var (
	defaultStoragePath = filepath.Join(".viam", "video-storage")
	defaultUploadPath  = filepath.Join(".viam", "capture", "video-upload")
)

// ComponentModel is a component model that uses the generic API.
var ComponentModel = resource.ModelNamespace("viam").WithFamily("viamrtsp").WithModel("video-store")

// ServiceModel is a service model that uses the video service API.
var ServiceModel = resource.ModelNamespace("viam").WithFamily("viamrtsp").WithModel("video-service")

func init() {
	resource.RegisterComponent(generic.API, ComponentModel, resource.Registration[resource.Resource, *Config]{
		Constructor: New,
	})
	resource.RegisterService(video.API, ServiceModel, resource.Registration[resource.Resource, *Config]{
		Constructor: New,
	})
}

type service struct {
	resource.Named
	resource.AlwaysRebuild
	logger  logging.Logger
	vs      videostore.VideoStore
	rsMux   *rawSegmenterMux
	workers *utils.StoppableWorkers
	// name of the source camera, empty when none is configured
	cameraName string
}

// Ensure service implements video.Service at compile time.
var _ video.Service = (*service)(nil)

// New creates a new videostore.
func New(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
	newConf, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		logger.Error(err.Error())
		return nil, err
	}
	vsConfig, err := applyDefaults(newConf, conf.ResourceName().Name)
	if err != nil {
		return nil, err
	}
	var vs videostore.VideoStore
	var mux *rawSegmenterMux
	if newConf.Camera != nil {
		c, err := camera.FromProvider(deps, *newConf.Camera)
		if err != nil {
			return nil, err
		}
		rtpVs, err := videostore.NewRTPVideoStore(ctx, videostore.Config{
			Name:    vsConfig.Name,
			Type:    videostore.SourceTypeRTP,
			Storage: vsConfig.Storage,
		}, logger)
		if err != nil {
			return nil, err
		}

		mux = newRawSegmenterMux(rtpVs.Segmenter(), c.Name(), logger)
		if err := mux.init(); err == nil {
			vs = rtpVs
		} else {
			rtpVs.Close()
			vsConfig.FramePoller.Camera = c
			fVs, err := videostore.NewFramePollingVideoStore(ctx, videostore.Config{
				Name:        vsConfig.Name,
				Type:        videostore.SourceTypeFrame,
				Storage:     vsConfig.Storage,
				Encoder:     vsConfig.Encoder,
				FramePoller: vsConfig.FramePoller,
			}, logger)
			if err != nil {
				return nil, err
			}
			vs = fVs
		}
	} else {
		vs, err = videostore.NewReadOnlyVideoStore(ctx, videostore.Config{
			Name:    vsConfig.Name,
			Type:    videostore.SourceTypeReadOnly,
			Storage: vsConfig.Storage,
		}, logger)
		if err != nil {
			return nil, err
		}
	}

	s := &service{
		Named:   conf.ResourceName().AsNamed(),
		logger:  logger,
		vs:      vs,
		rsMux:   mux,
		workers: utils.NewBackgroundStoppableWorkers(),
	}
	if newConf.Camera != nil {
		s.cameraName = *newConf.Camera
	}
	return s, nil
}

// Status reports whether the video store is recording, its disk usage, and the state of its
// source camera.
func (s *service) Status(ctx context.Context) (map[string]interface{}, error) {
	state, err := s.vs.GetStorageState(ctx)
	if err != nil {
		return nil, err
	}
	var source *videostore.SourceState
	if provider, ok := s.vs.(videostore.SourceStateProvider); ok {
		sourceState := provider.SourceState()
		// An RTP store is handed packets and does not know which camera they come from.
		if sourceState.CameraName == "" {
			sourceState.CameraName = s.cameraName
		}
		source = &sourceState
	}
	return vscamera.StatusResponse(state, source, time.Now()), nil
}

func (s *service) Close(_ context.Context) error {
	if err := s.rsMux.close(); err != nil {
		return err
	}
	s.vs.Close()
	s.workers.Stop()
	return nil
}

// GetVideo streams video chunks between the given timestamps.
func (s *service) GetVideo(
	ctx context.Context,
	startTime, endTime time.Time,
	videoCodec, videoContainer string,
	_ map[string]interface{},
) (chan *video.Chunk, error) {
	s.logger.Debugf(
		"GetVideo called with startTime: %s, endTime: %s, videoCodec: %s, videoContainer: %s",
		startTime.Format(time.RFC3339),
		endTime.Format(time.RFC3339),
		videoCodec,
		videoContainer,
	)

	container, err := parseContainerFormat(videoContainer)
	if err != nil {
		return nil, err
	}

	req := &videostore.FetchRequest{
		From:      startTime,
		To:        endTime,
		Container: container,
	}
	ch := make(chan *video.Chunk)

	s.workers.Add(func(workerCtx context.Context) {
		defer close(ch)

		// Merge request ctx and worker ctx
		mergedCtx, cancel := context.WithCancel(workerCtx)
		defer cancel()
		stopAfterFunc := context.AfterFunc(ctx, cancel)
		defer stopAfterFunc()

		// emit sends a chunk to the channel, respecting context cancellation.
		// The outer select with default ensures we check for cancellation first,
		// avoiding Go's select non-determinism when both cases are ready.
		emit := func(chunk video.Chunk) error {
			select {
			case <-mergedCtx.Done():
				return mergedCtx.Err()
			default:
				select {
				case <-mergedCtx.Done():
					return mergedCtx.Err()
				case ch <- &video.Chunk{
					Data:      chunk.Data,
					Container: chunk.Container,
					// RequestID fill is handled by the GoSDK
				}:
					return nil
				}
			}
		}

		if err := s.vs.FetchStream(mergedCtx, req, emit); err != nil {
			s.logger.Error("GetVideo FetchStream failed: ", err)
		}
	})

	return ch, nil
}

func (s *service) DoCommand(ctx context.Context, command map[string]interface{}) (map[string]interface{}, error) {
	cmd, ok := command["command"].(string)
	if !ok {
		return nil, errors.New("invalid command type")
	}

	switch cmd {
	// Save command is used to concatenate video clips between the given timestamps.
	// The concatenated video file is then uploaded to the cloud the upload path.
	// The response contains the name of the uploaded file.
	case "save":
		s.logger.Debug("save command received")
		req, err := toSaveCommand(command)
		if err != nil {
			return nil, err
		}

		res, err := s.vs.Save(ctx, req)
		if err != nil {
			return nil, err
		}

		ret := map[string]interface{}{
			"command":  "save",
			"filename": res.Filename,
		}

		if req.Async {
			ret["status"] = "async"
		}
		return ret, nil
	case "fetch":
		s.logger.Debug("fetch command received")
		req, err := toFetchCommand(command)
		if err != nil {
			return nil, err
		}
		res, err := s.vs.Fetch(ctx, req)
		if err != nil {
			return nil, err
		}
		if len(res.Video) > maxGRPCSize {
			return nil, errors.New("video file size exceeds max grpc size")
		}
		// TODO(seanp): Do we need to encode the video bytes to base64?
		videoBytesBase64 := base64.StdEncoding.EncodeToString(res.Video)
		return map[string]interface{}{
			"command": "fetch",
			"video":   videoBytesBase64,
		}, nil
	case "get-storage-state":
		s.logger.Debug("get-storage-state command received")
		state, err := s.vs.GetStorageState(ctx)
		if err != nil {
			return nil, err
		}
		return vscamera.GetStorageStateDoCommandResponse(state), nil
	default:
		return nil, errors.New("invalid command")
	}
}

func toSaveCommand(command map[string]interface{}) (*videostore.SaveRequest, error) {
	fromStr, ok := command["from"].(string)
	if !ok {
		return nil, errors.New("from timestamp not found")
	}
	from, err := vsutils.ParseDateTimeString(fromStr)
	if err != nil {
		return nil, err
	}
	toStr, ok := command["to"].(string)
	if !ok {
		return nil, errors.New("to timestamp not found")
	}
	to, err := vsutils.ParseDateTimeString(toStr)
	if err != nil {
		return nil, err
	}
	metadata, ok := command["metadata"].(string)
	if !ok {
		metadata = ""
	}
	async, ok := command["async"].(bool)
	if !ok {
		async = false
	}
	var tags []string
	if rawTags, ok := command["tags"].([]interface{}); ok {
		for _, t := range rawTags {
			if s, ok := t.(string); ok {
				tags = append(tags, s)
			}
		}
	}
	return &videostore.SaveRequest{
		From:     from,
		To:       to,
		Metadata: metadata,
		Async:    async,
		Tags:     tags,
	}, nil
}

func toFetchCommand(command map[string]interface{}) (*videostore.FetchRequest, error) {
	fromStr, ok := command["from"].(string)
	if !ok {
		return nil, errors.New("from timestamp not found")
	}
	from, err := vsutils.ParseDateTimeString(fromStr)
	if err != nil {
		return nil, err
	}
	toStr, ok := command["to"].(string)
	if !ok {
		return nil, errors.New("to timestamp not found")
	}
	to, err := vsutils.ParseDateTimeString(toStr)
	if err != nil {
		return nil, err
	}
	container := videostore.ContainerDefault
	if containerStr, ok := command["container"].(string); ok {
		container, err = parseContainerFormat(containerStr)
		if err != nil {
			return nil, err
		}
	}
	return &videostore.FetchRequest{From: from, To: to, Container: container}, nil
}

// parseContainerFormat parses a container format string and returns the corresponding ContainerFormat.
func parseContainerFormat(s string) (videostore.ContainerFormat, error) {
	switch s {
	case "", "default":
		return videostore.ContainerDefault, nil
	case "mp4":
		return videostore.ContainerMP4, nil
	case "fmp4":
		return videostore.ContainerFMP4, nil
	default:
		return videostore.ContainerDefault, errors.New("invalid container format: must be 'mp4', 'fmp4', or empty")
	}
}
