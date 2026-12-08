package nativecapture

import (
	"strings"
	"testing"
)

const validProbe = `{"protocol":7,"platform":"windows","platformBuild":"26200","videoCapture":true,"processAudio":true,"systemAudio":true,"softwareVP8":true,"adapters":[{"index":0,"name":"GPU","identity":"0x0:0x1","hardwareH264":[{"index":0,"name":"H264","identity":"{encoder}"}]}]}`

func TestDecodeProbeSeparatesCaptureAudioAndHardwareEncode(t *testing.T) {
	capabilities, err := decodeProbe([]byte(validProbe))
	if err != nil {
		t.Fatal(err)
	}
	summary := capabilities.Summary()
	if !summary.Video || !summary.ProcessAudio || !summary.SystemAudio ||
		!summary.HardwareH264 || !summary.SoftwareVP8 {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestDecodeProbeReadsOptionalHardwareAV1(t *testing.T) {
	capabilities, err := decodeProbe([]byte(validProbe))
	if err != nil || capabilities.Summary().HardwareAV1 {
		t.Fatal("a probe without AV1 encoders advertised AV1", err)
	}
	withAV1 := strings.Replace(validProbe, `"identity":"{encoder}"}]}`,
		`"identity":"{encoder}"}],"hardwareAV1":[{"index":0,"name":"AV1","identity":"{av1}"}]}`, 1)
	capabilities, err = decodeProbe([]byte(withAV1))
	if err != nil || !capabilities.Summary().HardwareAV1 || !capabilities.Summary().HardwareH264 {
		t.Fatal("hardware AV1 encoder was not reported", err)
	}
	for _, invalid := range []string{
		strings.Replace(withAV1, `"hardwareAV1":[{"index":0,"name":"AV1","identity":"{av1}"}]`,
			`"hardwareAV1":[{"index":0,"name":"AV1","identity":"{av1}"},{"index":0,"name":"AV1 2","identity":"{av2}"}]`, 1),
		strings.Replace(withAV1, `"name":"AV1"`, `"name":""`, 1),
	} {
		if _, err := decodeProbe([]byte(invalid)); err == nil {
			t.Fatalf("invalid AV1 encoder list was accepted: %s", invalid)
		}
	}
}

func TestDecodeProbeRejectsUnknownTrailingAndDuplicateData(t *testing.T) {
	tests := []string{
		strings.Replace(validProbe, `"protocol":7`, `"protocol":7,"extra":true`, 1),
		strings.Replace(validProbe, `"protocol":7`, `"protocol":6`, 1),
		validProbe + `{}`,
		strings.Replace(validProbe, `"adapters":[`, `"adapters":[{"index":0,"name":"GPU 2","identity":"0x0:0x2","hardwareH264":[]},`, 1),
	}
	for _, payload := range tests {
		if _, err := decodeProbe([]byte(payload)); err == nil {
			t.Fatalf("invalid probe was accepted: %s", payload)
		}
	}
}

func TestAudioExclusionCapabilityRequiresExplicitSupportAndMixing(t *testing.T) {
	capabilities, err := decodeProbe([]byte(validProbe))
	if err != nil || capabilities.Summary().ProcessAudioExclusion {
		t.Fatal("old capture probe advertised audio exclusion", err)
	}
	capabilities, err = decodeProbe([]byte(strings.Replace(validProbe, `"processAudio":true`,
		`"processAudio":true,"processAudioExclusion":true,"microphone":true`, 1)))
	if err != nil || !capabilities.Summary().ProcessAudioExclusion {
		t.Fatal("explicit audio exclusion capability was lost", err)
	}
	capabilities.Microphone = false
	if capabilities.Summary().ProcessAudioExclusion {
		t.Fatal("audio exclusion requires the replaceable mixed source")
	}
}

func TestSummaryDoesNotConflateVideoAudioAndEncoder(t *testing.T) {
	capabilities, err := decodeProbe([]byte(
		`{"protocol":7,"platform":"windows","platformBuild":"19045","videoCapture":true,"processAudio":false,"systemAudio":true,"adapters":[{"index":0,"name":"GPU","identity":"0x0:0x1","hardwareH264":[]}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	summary := capabilities.Summary()
	if !summary.Video || summary.ProcessAudio || !summary.SystemAudio ||
		summary.HardwareH264 || summary.CaptureBorderControl {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestCaptureBorderCapabilityRequiresCaptureAndExplicitSupport(t *testing.T) {
	for _, supported := range []bool{false, true} {
		payload := validProbe
		if supported {
			payload = strings.Replace(payload, `"videoCapture":true`, `"videoCapture":true,"captureBorderControl":true`, 1)
		}
		capabilities, err := decodeProbe([]byte(payload))
		if err != nil || capabilities.Summary().CaptureBorderControl != supported {
			t.Fatalf("capture border support = %v, error = %v", capabilities.Summary(), err)
		}
		capabilities.VideoCapture = false
		if capabilities.Summary().CaptureBorderControl {
			t.Fatal("border control was advertised without video capture")
		}
	}
}

func TestDebugSnapshotCapabilityRequiresWindowsVideoCapture(t *testing.T) {
	for _, platform := range []string{"windows", "linux", "darwin"} {
		payload := strings.Replace(validProbe, "windows", platform, 1)
		capabilities, err := decodeProbe([]byte(payload))
		if err != nil || capabilities.Summary().DebugSnapshot != (platform == "windows") {
			t.Fatalf("%s snapshot support = %v, error = %v", platform, capabilities.Summary().DebugSnapshot, err)
		}
		capabilities.VideoCapture = false
		if capabilities.Summary().DebugSnapshot {
			t.Fatalf("%s advertised snapshot support without video capture", platform)
		}
	}
}
