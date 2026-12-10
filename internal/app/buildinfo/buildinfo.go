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
// newest stable tag and the commits after it, such as v2.9.0+146.
func Version() string {
	version := strings.TrimSpace(Release)
	build := semver.Build(version)
	release := strings.TrimSuffix(version, build)
	if release != "" && semver.Canonical(release) == release && semver.Prerelease(release) == "" &&
		(build == "" || privateBuild.MatchString(build)) {
		return version
	}
	return "development"
}

var privateBuild = regexp.MustCompile(`^\+[1-9][0-9]*$`)
