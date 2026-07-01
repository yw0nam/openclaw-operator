/*
Copyright 2026 Paperclip Inc.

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

package controller

import (
	"strconv"
	"testing"
	"time"
)

func TestShouldIdleSuspend(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	stamp := func(ago time.Duration) map[string]string {
		return map[string]string{LastActiveAnnotation: strconv.FormatInt(now.Add(-ago).Unix(), 10)}
	}
	cases := []struct {
		name        string
		annotations map[string]string
		window      time.Duration
		want        bool
	}{
		{"idle past window", stamp(2 * time.Hour), time.Hour, true},
		{"idle exactly at window", stamp(time.Hour), time.Hour, true},
		{"active within window", stamp(10 * time.Minute), time.Hour, false},
		{"disabled (zero window)", stamp(99 * time.Hour), 0, false},
		{"never active (no annotation)", map[string]string{}, time.Hour, false},
		{"nil annotations", nil, time.Hour, false},
		{"garbage annotation", map[string]string{LastActiveAnnotation: "nope"}, time.Hour, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldIdleSuspend(tc.annotations, tc.window, now); got != tc.want {
				t.Errorf("shouldIdleSuspend = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShouldSeedLastActive(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		window      time.Duration
		want        bool
	}{
		{"missing annotation, enabled", map[string]string{}, time.Hour, true},
		{"nil annotations, enabled", nil, time.Hour, true},
		{"present annotation", map[string]string{LastActiveAnnotation: "123"}, time.Hour, false},
		{"missing but disabled", map[string]string{}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSeedLastActive(tc.annotations, tc.window); got != tc.want {
				t.Errorf("shouldSeedLastActive = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIdleSuspendAfter(t *testing.T) {
	cases := map[string]time.Duration{
		"":     0,
		"0":    0,
		"-5m":  0,
		"junk": 0,
		"1h":   time.Hour,
		"30m":  30 * time.Minute,
	}
	for in, want := range cases {
		t.Setenv("OPENCLAW_IDLE_SUSPEND_AFTER", in)
		if got := idleSuspendAfter(); got != want {
			t.Errorf("idleSuspendAfter(%q) = %v, want %v", in, got, want)
		}
	}
}
