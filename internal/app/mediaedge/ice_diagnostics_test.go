package mediaedge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/pion/webrtc/v4"
)

func TestICEChecksLogCountersWithoutPrivateFields(t *testing.T) {
	report := webrtc.StatsReport{
		"private-local": webrtc.ICECandidateStats{
			ID: "private-local", Type: webrtc.StatsTypeLocalCandidate,
			CandidateType: webrtc.ICECandidateTypeHost, Protocol: "udp",
			IP: "192.0.2.1", Port: 54321, URL: "private-url", TransportID: "private-transport",
		},
		"private-remote": webrtc.ICECandidateStats{
			ID: "private-remote", Type: webrtc.StatsTypeRemoteCandidate,
			CandidateType: webrtc.ICECandidateTypeSrflx, Protocol: "udp", IP: "198.51.100.7", Port: 40000,
		},
		"private-prflx": webrtc.ICECandidateStats{
			ID: "private-prflx", Type: webrtc.StatsTypeRemoteCandidate,
			CandidateType: webrtc.ICECandidateTypePrflx, Protocol: "udp", IP: "198.51.100.7", Port: 40001,
		},
		"retired": webrtc.ICECandidateStats{
			ID: "retired", Type: webrtc.StatsTypeLocalCandidate,
			CandidateType: webrtc.ICECandidateTypeHost, Protocol: "udp", Deleted: true,
		},
		"private-silent": webrtc.ICECandidatePairStats{
			ID: "private-silent", LocalCandidateID: "private-local", RemoteCandidateID: "private-remote",
			State: webrtc.StatsICECandidatePairStateInProgress, RequestsSent: 30,
		},
		"private-heard": webrtc.ICECandidatePairStats{
			ID: "private-heard", LocalCandidateID: "private-local", RemoteCandidateID: "private-prflx",
			State: webrtc.StatsICECandidatePairStateInProgress, RequestsSent: 2, RequestsReceived: 5, ResponsesSent: 5,
		},
	}
	for index := range maxLoggedICEPairs {
		id := fmt.Sprintf("private-frozen-%02d", index)
		report[id] = webrtc.ICECandidatePairStats{
			ID: id, LocalCandidateID: "private-local", RemoteCandidateID: "private-remote",
			State: webrtc.StatsICECandidatePairStateFrozen,
		}
	}
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	writeICEChecks(logger, webrtc.PeerConnectionStateConnecting, report, "direction", "inbound")

	text := output.String()
	for _, private := range []string{"private-", "192.0.2.", "198.51.100.", "54321", "40000", "40001"} {
		if strings.Contains(text, private) {
			t.Fatalf("ICE summary exposed %q", private)
		}
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 1+maxLoggedICEPairs {
		t.Fatalf("got %d lines, want a summary and %d pairs", len(lines), maxLoggedICEPairs)
	}
	var summary struct {
		Event           string         `json:"event"`
		Direction       string         `json:"direction"`
		ConnectionState string         `json:"connectionState"`
		Local           map[string]int `json:"local"`
		Remote          map[string]int `json:"remote"`
		Pairs           int            `json:"pairs"`
		OmittedPairs    int            `json:"omittedPairs"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Event != "media-ice-candidates" || summary.Direction != "inbound" ||
		summary.ConnectionState != "connecting" || summary.Local["host"] != 1 ||
		summary.Remote["srflx"] != 1 || summary.Remote["prflx"] != 1 ||
		summary.Pairs != maxLoggedICEPairs+2 || summary.OmittedPairs != 2 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	type pairLine struct {
		Event            string `json:"event"`
		RemoteType       string `json:"remoteType"`
		Protocol         string `json:"protocol"`
		State            string `json:"state"`
		RequestsSent     uint64 `json:"requestsSent"`
		RequestsReceived uint64 `json:"requestsReceived"`
		ResponsesSent    uint64 `json:"responsesSent"`
	}
	var first, second pairLine
	if err := json.Unmarshal([]byte(lines[1]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &second); err != nil {
		t.Fatal(err)
	}
	// The pair that heard from the peer leads, then the one that only sent.
	if first.Event != "media-ice-pair" || first.RemoteType != "prflx" || first.Protocol != "udp" ||
		first.RequestsReceived != 5 || first.ResponsesSent != 5 {
		t.Fatalf("unexpected first pair: %+v", first)
	}
	if second.RemoteType != "srflx" || second.State != "in-progress" || second.RequestsSent != 30 {
		t.Fatalf("unexpected second pair: %+v", second)
	}
}

// The owner's Close must read the counters before Pion releases the agent.
func TestEdgeCloseLogsLiveICECounters(t *testing.T) {
	engine, err := NewEngine(EngineOptions{BindAddress: "127.0.0.1:0", IncludeLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	source, err := engine.NewSource("vp8", 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "ice-counters"})
	if err != nil {
		t.Fatal(err)
	}
	connectEdgeToReceiver(t, edge, newReceiver(t))

	var output lockedBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	closeErr := edge.Close()
	slog.SetDefault(previous)
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	var summary, succeeded bool
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var entry struct {
			Event             string `json:"event"`
			ConnectionID      string `json:"connectionId"`
			Direction         string `json:"direction"`
			ConnectionState   string `json:"connectionState"`
			State             string `json:"state"`
			ResponsesReceived uint64 `json:"responsesReceived"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil || entry.Direction != "outbound" {
			continue
		}
		if entry.ConnectionID == "" || strings.Contains(entry.ConnectionID, "ice-counters") {
			t.Fatalf("connection id was not hashed: %q", entry.ConnectionID)
		}
		switch entry.Event {
		case "media-ice-candidates":
			summary = entry.ConnectionState == "connected"
		case "media-ice-pair":
			succeeded = succeeded || entry.State == "succeeded" && entry.ResponsesReceived > 0
		}
	}
	if !summary || !succeeded {
		t.Fatalf("close did not log live ICE counters:\n%s", output.String())
	}
}

// Pion and LiveKit goroutines may log through the default logger concurrently.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
