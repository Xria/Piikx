package nativeagora

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testConfig() StartConfig {
	return StartConfig{
		AppID: strings.Repeat("ab", 16), Channel: "Test/[a]!_~ -", UID: 8675309,
		Token: "example-token", EncryptionSecret: strings.Repeat("fa", 24),
		EncryptionSalt:    base64.StdEncoding.EncodeToString(make([]byte, 32)),
		TargetBitrateKbps: 90_000, Width: 1920, Height: 1080, FPS: 60, Audio: true,
		AudioBitrate: 128_000,
	}
}

func TestStartConfig(t *testing.T) {
	config := testConfig()
	if err := config.Validate(); err != nil || config.TargetBitrateKbps != 50_000 {
		t.Fatalf("validate=%v bitrate=%d", err, config.TargetBitrateKbps)
	}
	if ClampTargetBitrateKbps(-1) != 100 {
		t.Fatal("low bitrate was not clamped")
	}
	for name, change := range map[string]func(*StartConfig){
		"app id":             func(c *StartConfig) { c.AppID = strings.Repeat("g", 32) },
		"channel":            func(c *StartConfig) { c.Channel = "not*valid" },
		"uid":                func(c *StartConfig) { c.UID = 0 },
		"token nul":          func(c *StartConfig) { c.Token = "example\x00token" },
		"token length":       func(c *StartConfig) { c.Token = strings.Repeat("a", 2049) },
		"secret":             func(c *StartConfig) { c.EncryptionSecret = strings.Repeat("a", 64) },
		"salt length":        func(c *StartConfig) { c.EncryptionSalt = "AA==" },
		"salt trailing bits": func(c *StartConfig) { c.EncryptionSalt = strings.Repeat("A", 42) + "B=" },
	} {
		t.Run(name, func(t *testing.T) {
			config := testConfig()
			change(&config)
			if err := config.Validate(); err == nil {
				t.Fatal("accepted invalid config")
			}
		})
	}
}

func TestFraming(t *testing.T) {
	payload, err := EncodeVideoPayload(-2, 1280, 720, 60, []byte{0, 0, 1, 0x65})
	if err != nil {
		t.Fatal(err)
	}
	var pipe bytes.Buffer
	video := Frame{Type: TypeVideoFrame, Flags: FlagKeyFrame, Payload: payload}
	if err = WriteFrame(&pipe, video); err != nil {
		t.Fatal(err)
	}
	want := []byte{1, 2, 1, 0, 24, 0, 0, 0, 0xfe, 255, 255, 255, 255, 255, 255, 255,
		0, 5, 0, 0, 0xd0, 2, 0, 0, 60, 0, 0, 0, 0, 0, 1, 0x65}
	if !bytes.Equal(pipe.Bytes(), want) {
		t.Fatalf("wire bytes = %x", pipe.Bytes())
	}
	decoded, err := ReadFrame(&pipe)
	if err != nil || decoded.Type != video.Type || decoded.Flags != video.Flags || !bytes.Equal(decoded.Payload, video.Payload) {
		t.Fatalf("round trip failed: %v", err)
	}
	if _, err = ReadFrame(&pipe); !errors.Is(err, io.EOF) {
		t.Fatalf("empty pipe error = %v", err)
	}
	for _, header := range [][]byte{
		{2, TypeVideoFrame, 0, 0, 0, 0, 0, 0},
		{1, TypeVideoFrame, 2, 0, 0, 0, 0, 0},
		{1, TypeStart, 1, 0, 0, 0, 0, 0},
		{1, TypeStart, 0, 0, 1, 0, 1, 0},
		{1, TypeVideoFrame, 0, 0, 1, 0, 128, 0},
		{1, 0xff, 0, 0, 0, 0, 0, 0},
	} {
		if _, err = ReadFrame(bytes.NewReader(header)); !errors.Is(err, errFrame) {
			t.Fatalf("invalid header %x yielded %v", header, err)
		}
	}
	if _, err = ReadFrame(bytes.NewReader(want[:len(want)-1])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation yielded %v", err)
	}
	if err = WriteFrame(&pipe, Frame{Type: TypeError, Payload: make([]byte, maxControlPayload+1)}); !errors.Is(err, errFrame) {
		t.Fatalf("oversized event yielded %v", err)
	}
	pcm := make([]byte, 2*audio10ms)
	pcm[0] = 9
	audio, err := EncodeAudioPayload(42, pcm)
	if err != nil || binary.LittleEndian.Uint64(audio) != 42 || !bytes.Equal(audio[audioPrefix:], pcm) {
		t.Fatal("audio payload mismatch")
	}
	if _, err = EncodeAudioPayload(0, pcm[:audio10ms-1]); err == nil {
		t.Fatal("accepted partial PCM")
	}
}

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "piik-agora-publish.exe")
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(exe)
	for _, name := range RequiredDLLs[:len(RequiredDLLs)-1] {
		write(filepath.Join(dir, name))
	}
	last := filepath.Join(dir, RequiredDLLs[len(RequiredDLLs)-1])
	if err := os.Mkdir(last, 0700); err != nil {
		t.Fatal(err)
	}
	if Available(exe) || Available("") {
		t.Fatal("incomplete runtime is available")
	}
	if err := os.Remove(last); err != nil {
		t.Fatal(err)
	}
	write(last)
	if !Available(exe) {
		t.Fatal("complete runtime is unavailable")
	}
}
