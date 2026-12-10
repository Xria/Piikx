// Package buildinfo owns the build identity shared by App entry points.
package buildinfo

import (
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/mod/semver"
)

// Packagers inject these values into desktop and mobile builds.
var Release = "development"
var Revision = "development"

func PackageTarget() string {
	if runtime.GOOS == "android" {
		return "android-universal"
	}
	return runtime.GOOS + "-" + runtime.GOARCH
}

// Version is a stable release, or an untagged private build named after its
// newest stable tag with the commits after it as a fourth number, such as v2.9.0.146.
func Version() string {
	version := strings.TrimSpace(Release)
	release := version
	if match := privateBuild.FindStringSubmatch(version); match != nil {
		release = match[1]
	}
	if release != "" && semver.Canonical(release) == release && semver.Prerelease(release) == "" {
		return version
	}
	return "development"
}

var privateBuild = regexp.MustCompile(`^(v[0-9]+\.[0-9]+\.[0-9]+)\.[1-9][0-9]*$`)
