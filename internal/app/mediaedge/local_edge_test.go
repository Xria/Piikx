package mediaedge

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

func TestLocalEdgeBindsLoopbackOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{
		IncludeLoopback: true,
		PeerInterface:   func() string { return "piik-test-unavailable-interface" },
	})
	check(err)
	t.Cleanup(func() { _ = engine.Close() })
	source, err := engine.NewSource("vp8", 1, 1, nil)
	check(err)
	t.Cleanup(func() { _ = source.Close() })
	edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "local-preview", Local: true})
	check(err)
	if ip := edge.socket.mux.LocalAddr().(*net.UDPAddr).IP; !ip.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("local edge bound to %v, want 127.0.0.1", ip)
	}

	const offerID = "local_loopback_1"
	offer, err := edge.CreateLocalOffer(ctx, offerID, false)
	check(err)
	foundCandidate := false
	for line := range strings.SplitSeq(offer.SDP, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "a=candidate:")
		if !ok {
			continue
		}
		foundCandidate = true
		candidate, err := ice.UnmarshalCandidate(value)
		if err != nil {
			t.Fatalf("invalid ICE candidate %q: %v", value, err)
		}
		if ip := net.ParseIP(candidate.Address()); !ip.IsLoopback() || ip.To4() == nil {
			t.Fatalf("ICE candidate address %q is outside IPv4 loopback", candidate.Address())
		}
	}
	if !foundCandidate {
		t.Fatal("local offer has no ICE candidates")
	}

	receiver := newReceiver(t)
	t.Cleanup(func() { _ = receiver.Close() })
	check(receiver.SetRemoteDescription(offer))
	gathered := webrtc.GatheringCompletePromise(receiver)
	_, err = (&Receiver{connection: receiver}).createAnswer()
	check(err)
	waitSignal(t, gathered, "answer ICE gathering")
	check(edge.SetAnswer(*receiver.LocalDescription(), offerID))
	for edge.State() != webrtc.PeerConnectionStateConnected {
		if ctx.Err() != nil {
			t.Fatalf("edge state = %s: %v", edge.State(), ctx.Err())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLocalRestartRetainsMediaAndRejectsStaleAnswers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	engine, err := NewEngine(EngineOptions{BindAddress: "127.0.0.1:0", IncludeLoopback: true})
	check(err)
	t.Cleanup(func() { _ = engine.Close() })
	source, err := engine.NewSource("vp8", 1, 1, nil)
	check(err)
	t.Cleanup(func() { _ = source.Close() })
	edge, err := engine.NewEdge(source, EdgeOptions{ConnectionID: "local-preview", Local: true})
	check(err)
	t.Cleanup(func() { _ = edge.Close() })
	receiver := newReceiver(t)
	t.Cleanup(func() { _ = receiver.Close() })
	connection, transport, sender := edge.connection, edge.transport, edge.sender
	answer := func(offer webrtc.SessionDescription) webrtc.SessionDescription {
		t.Helper()
		check(receiver.SetRemoteDescription(offer))
		description, err := receiver.CreateAnswer(nil)
		check(err)
		gathered := webrtc.GatheringCompletePromise(receiver)
		check(receiver.SetLocalDescription(description))
		select {
		case <-gathered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return *receiver.LocalDescription()
	}
	ufrag := func(sdp string) string {
		for _, line := range strings.Split(sdp, "\r\n") {
			if strings.HasPrefix(line, "a=ice-ufrag:") {
				return line
			}
		}
		t.Fatal("missing ICE credentials")
		return ""
	}
	initial, err := edge.CreateLocalOffer(ctx, "local_offer_1", false)
	check(err)
	if !strings.Contains(initial.SDP, "a=candidate:") || edge.localCandidates != nil {
		t.Fatal("local bridge did not use complete SDP")
	}
	oldAnswer := answer(initial)
	check(edge.SetAnswer(oldAnswer, "local_offer_1"))
	check(edge.SetAnswer(oldAnswer, "local_offer_1")) // Same transaction is idempotent.
	for _, offerID := range []string{"local_offer_2", "local_offer_3"} {
		offer, err := edge.CreateLocalOffer(ctx, offerID, true)
		check(err)
		if ufrag(initial.SDP) == ufrag(offer.SDP) {
			t.Fatal("restart reused ICE credentials")
		}
		if err = edge.SetAnswer(oldAnswer, "local_offer_1"); err == nil {
			t.Fatal("stale answer was accepted into a newer negotiation")
		}
		if _, err = edge.CreateLocalOffer(ctx, "overlapping_offer", true); err == nil {
			t.Fatal("an unanswered negotiation was replaced")
		}
		check(edge.SetAnswer(answer(offer), offerID))
		if edge.connection != connection || edge.transport != transport || edge.sender != sender || edge.source != source {
			t.Fatal("ICE recovery replaced a media owner")
		}
		initial = offer
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = edge.CreateLocalOffer(canceled, "canceled_offer", true); err == nil {
		t.Fatal("canceled operation changed negotiation")
	}
	if edge.localOfferID != "local_offer_3" {
		t.Fatal("canceled operation replaced offer identity")
	}
	check(edge.Close())
	if _, err = edge.CreateLocalOffer(ctx, "retired_offer", true); err == nil {
		t.Fatal("restart reopened a retired edge")
	}
}
