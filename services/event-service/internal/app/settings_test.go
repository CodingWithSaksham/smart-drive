package app

import (
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
)

// An unwired rollout switch would pass every other test and do nothing in
// production, in either direction.
func TestTheChecksumSettingReachesTheService(t *testing.T) {
	for _, on := range []bool{true, false} {
		if got := serviceSettings(&config.Config{UploadChecksumSigning: on}).UploadChecksumSigning; got != on {
			t.Errorf("UploadChecksumSigning = %v with the setting %v", got, on)
		}
	}
}
