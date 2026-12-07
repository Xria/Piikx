package nativeagora

import (
	"os"
	"path/filepath"
	"runtime"
)

var RequiredDLLs = []string{
	"agora_rtc_sdk.dll", "libagora-fdkaac.dll", "libagora-soundtouch.dll",
	"libagora_ffmpeg.dll", "libaosl.dll", "video_dec.dll",
}

func PackagedExecutable() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(executable), "runtime", "agora", "piik-agora-publish.exe")
}

func Available(executable string) bool {
	if executable == "" || !regularFile(executable) {
		return false
	}
	for _, name := range RequiredDLLs {
		if !regularFile(filepath.Join(filepath.Dir(executable), name)) {
			return false
		}
	}
	return true
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
