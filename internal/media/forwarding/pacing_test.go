package forwarding

import (
	"testing"

	"github.com/livekit/livekit-server/pkg/sfu/ccutils"
	packetpacer "github.com/livekit/mediatransportutil/pkg/pacer"
	"github.com/livekit/protocol/logger"
)

type bitrateRecordingPacer struct {
	packetpacer.Pacer
	bitrate int
}

func (pacer *bitrateRecordingPacer) SetBitrate(bitrate int) { pacer.bitrate = bitrate }

func TestBoundedPacerProbeRates(t *testing.T) {
	log := logger.GetDiscardLogger()
	scheduler := &bitrateRecordingPacer{Pacer: packetpacer.NewNoQueue(log)}
	queue := newBoundedPacer(scheduler, log, 10, nil)
	defer queue.Stop()

	assertRate := func(phase string, want int) {
		t.Helper()
		if scheduler.bitrate != want {
			t.Fatalf("%s: pacing rate = %d, want %d", phase, scheduler.bitrate, want)
		}
	}

	queue.SetBitrate(20_000_000)
	assertRate("steady state", 30_000_000)
	probe := ccutils.ProbeClusterInfo{Id: 1, Goal: ccutils.ProbeClusterGoal{DesiredBps: 23_000_000}}
	queue.StartProbeCluster(probe)
	assertRate("probe", 23_000_000)
	if ended := queue.EndProbeCluster(probe.Id); ended.Id != probe.Id || ended.Result.EndTime == 0 {
		t.Fatalf("probe did not complete: %+v", ended)
	}
	assertRate("restored steady state", 30_000_000)
	queue.SetBitrate(18_000_000)
	assertRate("updated steady state", 27_000_000)
}
