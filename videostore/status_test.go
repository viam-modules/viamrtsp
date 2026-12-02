package videostore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/viam-modules/video-store/videostore"
	"github.com/viam-modules/video-store/videostore/indexer"
	"go.viam.com/test"
)

// sourceStateVideoStore is a mock video store that also reports the state of its source.
type sourceStateVideoStore struct {
	*mockVideoStore
	source videostore.SourceState
}

func (m *sourceStateVideoStore) SourceState() videostore.SourceState {
	return m.source
}

func recentVideoState(context.Context) (*videostore.StorageState, error) {
	end := time.Now().Add(-10 * time.Second)
	state := &videostore.StorageState{StorageLimitGB: 100, StoragePath: "/video"}
	state.VideoRanges.Ranges = []indexer.VideoRange{{Start: end.Add(-time.Hour), End: end}}
	return state, nil
}

func TestStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("reports recording, disk usage and the rtp camera by its configured name", func(t *testing.T) {
		s := createTestService(t, &mockVideoStore{getStorageState: recentVideoState})
		s.cameraName = "rtsp-cam"
		s.vs = &sourceStateVideoStore{
			mockVideoStore: &mockVideoStore{getStorageState: recentVideoState},
			source:         videostore.SourceState{Type: videostore.SourceTypeRTP, LastFrameTime: time.Now()},
		}

		status, err := s.Status(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, status["recording"], test.ShouldBeTrue)
		diskUsage, ok := status["disk_usage"].(map[string]interface{})
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, diskUsage["storage_limit_gb"], test.ShouldEqual, 100.0)
		camera, ok := status["camera"].(map[string]interface{})
		test.That(t, ok, test.ShouldBeTrue)
		test.That(t, camera["name"], test.ShouldEqual, "rtsp-cam")
		test.That(t, camera["source"], test.ShouldEqual, "rtp")
		test.That(t, camera["active"], test.ShouldBeTrue)
	})

	t.Run("leaves out the camera when the store does not report its source", func(t *testing.T) {
		s := createTestService(t, &mockVideoStore{getStorageState: recentVideoState})
		status, err := s.Status(ctx)
		test.That(t, err, test.ShouldBeNil)
		test.That(t, status["recording"], test.ShouldBeTrue)
		_, hasCamera := status["camera"]
		test.That(t, hasCamera, test.ShouldBeFalse)
	})

	t.Run("returns the storage state error", func(t *testing.T) {
		s := createTestService(t, &mockVideoStore{
			getStorageState: func(context.Context) (*videostore.StorageState, error) {
				return nil, errors.New("indexer not initialized")
			},
		})
		_, err := s.Status(ctx)
		test.That(t, err, test.ShouldNotBeNil)
	})
}
