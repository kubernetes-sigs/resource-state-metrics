/*
Copyright 2026 The Kubernetes resource-state-metrics Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package version

import (
	"runtime/debug"
	"testing"
)

func TestVersionFromBuildInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{name: "tagged module", info: &debug.BuildInfo{Main: debug.Module{Version: "v0.2.0"}}, ok: true, want: "v0.2.0"},
		{
			name: "commit after a tag",
			info: &debug.BuildInfo{Main: debug.Module{Version: "v0.2.1-0.20261209083500-76385b88572f+dirty"}},
			ok:   true,
			want: "v0.2.1-0.20261209083500-76385b88572f+dirty",
		},
		{name: "no VCS information", info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, ok: true, want: ""},
		{name: "no build info", info: nil, ok: false, want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := versionFromBuildInfo(testCase.info, testCase.ok); got != testCase.want {
				t.Errorf("versionFromBuildInfo() = %q, want %q", got, testCase.want)
			}
		})
	}
}
