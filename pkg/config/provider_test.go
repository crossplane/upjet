// SPDX-FileCopyrightText: 2026 The Crossplane Authors <https://crossplane.io>
//
// SPDX-License-Identifier: Apache-2.0

//go:build !race

package config

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// Allocation must not grow with resources × patterns, which it does
// when each pattern is recompiled for each resource. Not run under
// -race: sync.Pool drops entries there, so each match may allocate.
func TestNewProviderCompilesListsOnce(t *testing.T) {
	// 200 resources matching no pattern: both lists are scanned in full.
	rs := make([]string, 200)
	for i := range rs {
		rs[i] = fmt.Sprintf(`"test_unused_%d":{"block":{"attributes":{"a":{"type":"string","optional":true}}}}`, i)
	}
	js := []byte(`{"format_version":"1.0","provider_schemas":{"test":{"resource_schemas":{` + strings.Join(rs, ",") + `}}}}`)
	alloc := func(patterns int) int64 {
		l := make([]string, patterns)
		for i := range l {
			l[i] = fmt.Sprintf("test_listed_%d$", i)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		NewProvider(js, "test", "example.org/test", nil, WithIncludeList(l), WithSkipList(l))
		runtime.ReadMemStats(&after)
		return int64(after.TotalAlloc - before.TotalAlloc)
	}
	// 16 KiB per pattern allows compiling each list once.
	if extra := alloc(100) - alloc(1); extra > 100*16<<10 {
		t.Errorf("NewProvider with 100 patterns per list allocated %d B more than with 1, want at most %d B", extra, 100*16<<10)
	}
}
