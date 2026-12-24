/*
 *
 * Copyright 2020 gRPC authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 */

package matcher

import (
	"regexp"
	"testing"

	"google.golang.org/grpc/metadata"
)

func TestHeaderMatcherConstructorsLowercaseKeys(t *testing.T) {
	tests := []struct {
		name    string
		matcher HeaderMatcher
		md      metadata.MD
	}{
		{name: "exact", matcher: NewHeaderExactMatcher("X-Test", "value", HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "regex", matcher: NewHeaderRegexMatcher("X-Test", regexp.MustCompile("value"), HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "range", matcher: NewHeaderRangeMatcher("X-Test", 1, 10, HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "5")},
		{name: "present", matcher: NewHeaderPresentMatcher("X-Test", true, HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "prefix", matcher: NewHeaderPrefixMatcher("X-Test", "val", HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "suffix", matcher: NewHeaderSuffixMatcher("X-Test", "lue", HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "contains", matcher: NewHeaderContainsMatcher("X-Test", "alu", HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
		{name: "string", matcher: NewHeaderStringMatcher("X-Test", NewExactStringMatcher("value", false), HeaderMatcherOptions{}), md: metadata.Pairs("x-test", "value")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if !test.matcher.Match(test.md) {
				t.Errorf("matcher with mixed-case key did not match lowercase metadata: %v", test.matcher)
			}
		})
	}
}

// Tests that a missing header never matches a value matcher, even if the match is
// inverted, unless it is treated as empty.
func TestHeaderMatcherMissingHeader(t *testing.T) {
	tests := []struct {
		name       string
		newMatcher func(HeaderMatcherOptions) HeaderMatcher
	}{
		{name: "exact", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher { return NewHeaderExactMatcher("th", "value", o) }},
		{name: "regex", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher {
			return NewHeaderRegexMatcher("th", regexp.MustCompile("^value$"), o)
		}},
		{name: "range", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher { return NewHeaderRangeMatcher("th", 0, 10, o) }},
		{name: "prefix", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher { return NewHeaderPrefixMatcher("th", "val", o) }},
		{name: "suffix", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher { return NewHeaderSuffixMatcher("th", "lue", o) }},
		{name: "contains", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher { return NewHeaderContainsMatcher("th", "alu", o) }},
		{name: "string", newMatcher: func(o HeaderMatcherOptions) HeaderMatcher {
			return NewHeaderStringMatcher("th", NewExactStringMatcher("value", false), o)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, opts := range []HeaderMatcherOptions{
				{},
				{Invert: true},
				{TreatMissingAsEmpty: true},
				{Invert: true, TreatMissingAsEmpty: true},
			} {
				want := opts.Invert && opts.TreatMissingAsEmpty
				if got := test.newMatcher(opts).Match(metadata.Pairs("other", "value")); got != want {
					t.Errorf("Match() with a missing header and options %+v = %v, want %v", opts, got, want)
				}
			}
		})
	}
}

func TestHeaderExactMatcherMatch(t *testing.T) {
	tests := []struct {
		name       string
		key, exact string
		md         metadata.MD
		want       bool
		invert     bool
	}{
		{
			name:  "one value one match",
			key:   "th",
			exact: "tv",
			md:    metadata.Pairs("th", "tv"),
			want:  true,
		},
		{
			name:  "two value one match",
			key:   "th",
			exact: "tv",
			md:    metadata.Pairs("th", "abc", "th", "tv"),
			// Doesn't match comma-concatenated string.
			want: false,
		},
		{
			name:  "two value match concatenated",
			key:   "th",
			exact: "abc,tv",
			md:    metadata.Pairs("th", "abc", "th", "tv"),
			want:  true,
		},
		{
			name:  "not match",
			key:   "th",
			exact: "tv",
			md:    metadata.Pairs("th", "abc"),
			want:  false,
		},
		{
			name:   "invert header not present",
			key:    "th",
			exact:  "tv",
			md:     metadata.Pairs(":method", "GET"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header match",
			key:    "th",
			exact:  "tv",
			md:     metadata.Pairs("th", "tv"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header not match",
			key:    "th",
			exact:  "tv",
			md:     metadata.Pairs("th", "tvv"),
			want:   true,
			invert: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hem := NewHeaderExactMatcher(tt.key, tt.exact, HeaderMatcherOptions{Invert: tt.invert})
			if got := hem.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderRegexMatcherMatch(t *testing.T) {
	tests := []struct {
		name          string
		key, regexStr string
		md            metadata.MD
		want          bool
		invert        bool
	}{
		{
			name:     "one value one match",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs("th", "tttvv"),
			want:     true,
		},
		{
			name:     "two value one match",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs("th", "abc", "th", "tttvv"),
			want:     false,
		},
		{
			name:     "two value match concatenated",
			key:      "th",
			regexStr: "^[abc]*,t+v*$",
			md:       metadata.Pairs("th", "abc", "th", "tttvv"),
			want:     true,
		},
		{
			name:     "no match",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs("th", "abc"),
			want:     false,
		},
		{
			name:     "no match because only part of value matches with regex",
			key:      "header",
			regexStr: "^a+$",
			md:       metadata.Pairs("header", "ab"),
			want:     false,
		},
		{
			name:     "match because full value matches with regex",
			key:      "header",
			regexStr: "^a+$",
			md:       metadata.Pairs("header", "aa"),
			want:     true,
		},
		{
			name:     "invert header not present",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs(":method", "GET"),
			want:     false,
			invert:   true,
		},
		{
			name:     "invert header match",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs("th", "tttvv"),
			want:     false,
			invert:   true,
		},
		{
			name:     "invert header not match",
			key:      "th",
			regexStr: "^t+v*$",
			md:       metadata.Pairs("th", "abc"),
			want:     true,
			invert:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hrm := NewHeaderRegexMatcher(tt.key, regexp.MustCompile(tt.regexStr), HeaderMatcherOptions{Invert: tt.invert})
			if got := hrm.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderRangeMatcherMatch(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		start, end int64
		md         metadata.MD
		want       bool
		invert     bool
	}{
		{
			name:  "match",
			key:   "th",
			start: 1, end: 10,
			md:   metadata.Pairs("th", "5"),
			want: true,
		},
		{
			name:  "equal to start",
			key:   "th",
			start: 1, end: 10,
			md:   metadata.Pairs("th", "1"),
			want: true,
		},
		{
			name:  "equal to end",
			key:   "th",
			start: 1, end: 10,
			md:   metadata.Pairs("th", "10"),
			want: false,
		},
		{
			name:  "negative",
			key:   "th",
			start: -10, end: 10,
			md:   metadata.Pairs("th", "-5"),
			want: true,
		},
		{
			name:  "invert header not present",
			key:   "th",
			start: 1, end: 10,
			md:     metadata.Pairs(":method", "GET"),
			want:   false,
			invert: true,
		},
		{
			name:  "invert header match",
			key:   "th",
			start: 1, end: 10,
			md:     metadata.Pairs("th", "5"),
			want:   false,
			invert: true,
		},
		{
			name:  "invert header not match",
			key:   "th",
			start: 1, end: 9,
			md:     metadata.Pairs("th", "10"),
			want:   true,
			invert: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hrm := NewHeaderRangeMatcher(tt.key, tt.start, tt.end, HeaderMatcherOptions{Invert: tt.invert})
			if got := hrm.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderPresentMatcherMatch(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		present bool
		md      metadata.MD
		want    bool
		invert  bool
	}{
		{
			name:    "want present is present",
			key:     "th",
			present: true,
			md:      metadata.Pairs("th", "tv"),
			want:    true,
		},
		{
			name:    "want present not present",
			key:     "th",
			present: true,
			md:      metadata.Pairs("abc", "tv"),
			want:    false,
		},
		{
			name:    "want not present is present",
			key:     "th",
			present: false,
			md:      metadata.Pairs("th", "tv"),
			want:    false,
		},
		{
			name:    "want not present is not present",
			key:     "th",
			present: false,
			md:      metadata.Pairs("abc", "tv"),
			want:    true,
		},
		{
			name:    "invert header not present",
			key:     "th",
			present: true,
			md:      metadata.Pairs(":method", "GET"),
			want:    true,
			invert:  true,
		},
		{
			name:    "invert header match",
			key:     "th",
			present: true,
			md:      metadata.Pairs("th", "tv"),
			want:    false,
			invert:  true,
		},
		{
			name:    "invert header not match",
			key:     "th",
			present: true,
			md:      metadata.Pairs(":method", "GET"),
			want:    true,
			invert:  true,
		},
		{
			name:    "present_empty_value",
			key:     "th",
			present: true,
			md:      metadata.Pairs("th", ""),
			want:    true,
		},
		{
			name:    "not_present_empty_value",
			key:     "th",
			present: false,
			md:      metadata.Pairs("th", ""),
			want:    false,
		},
		{
			name:    "invert_present_empty_value",
			key:     "th",
			present: true,
			md:      metadata.Pairs("th", ""),
			want:    false,
			invert:  true,
		},
		{
			name:    "empty_value_slice",
			key:     "th",
			present: true,
			md:      metadata.MD{"th": nil},
			want:    false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hpm := NewHeaderPresentMatcher(tt.key, tt.present, HeaderMatcherOptions{Invert: tt.invert})
			if got := hpm.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderPrefixMatcherMatch(t *testing.T) {
	tests := []struct {
		name        string
		key, prefix string
		md          metadata.MD
		want        bool
		invert      bool
	}{
		{
			name:   "one value one match",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "tv123"),
			want:   true,
		},
		{
			name:   "two value one match",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "abc", "th", "tv123"),
			want:   false,
		},
		{
			name:   "two value match concatenated",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "tv123", "th", "abc"),
			want:   true,
		},
		{
			name:   "not match",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "abc"),
			want:   false,
		},
		{
			name:   "invert header not present",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs(":method", "GET"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header match",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "tv123"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header not match",
			key:    "th",
			prefix: "tv",
			md:     metadata.Pairs("th", "abc"),
			want:   true,
			invert: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hpm := NewHeaderPrefixMatcher(tt.key, tt.prefix, HeaderMatcherOptions{Invert: tt.invert})
			if got := hpm.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderSuffixMatcherMatch(t *testing.T) {
	tests := []struct {
		name        string
		key, suffix string
		md          metadata.MD
		want        bool
		invert      bool
	}{
		{
			name:   "one value one match",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "123tv"),
			want:   true,
		},
		{
			name:   "two value one match",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "123tv", "th", "abc"),
			want:   false,
		},
		{
			name:   "two value match concatenated",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "abc", "th", "123tv"),
			want:   true,
		},
		{
			name:   "not match",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "abc"),
			want:   false,
		},
		{
			name:   "invert header not present",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs(":method", "GET"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header match",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "123tv"),
			want:   false,
			invert: true,
		},
		{
			name:   "invert header not match",
			key:    "th",
			suffix: "tv",
			md:     metadata.Pairs("th", "abc"),
			want:   true,
			invert: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hsm := NewHeaderSuffixMatcher(tt.key, tt.suffix, HeaderMatcherOptions{Invert: tt.invert})
			if got := hsm.Match(tt.md); got != tt.want {
				t.Errorf("match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHeaderStringMatch(t *testing.T) {
	tests := []struct {
		name   string
		key    string
		sm     StringMatcher
		invert bool
		md     metadata.MD
		want   bool
	}{
		{
			name: "should-match",
			key:  "th",
			sm: StringMatcher{
				exactMatch: newStringP("tv"),
			},
			invert: false,
			md:     metadata.Pairs("th", "tv"),
			want:   true,
		},
		{
			name: "not match",
			key:  "th",
			sm: StringMatcher{
				containsMatch: newStringP("tv"),
			},
			invert: false,
			md:     metadata.Pairs("th", "not-match"),
			want:   false,
		},
		{
			name: "invert string match",
			key:  "th",
			sm: StringMatcher{
				containsMatch: newStringP("tv"),
			},
			invert: true,
			md:     metadata.Pairs("th", "not-match"),
			want:   true,
		},
		{
			name: "header missing",
			key:  "th",
			sm: StringMatcher{
				containsMatch: newStringP("tv"),
			},
			invert: false,
			md:     metadata.Pairs("not-specified-key", "not-match"),
			want:   false,
		},
		{
			name: "header missing invert true",
			key:  "th",
			sm: StringMatcher{
				containsMatch: newStringP("tv"),
			},
			invert: true,
			md:     metadata.Pairs("not-specified-key", "not-match"),
			want:   false,
		},
		{
			name: "header empty string invert",
			key:  "th",
			sm: StringMatcher{
				containsMatch: newStringP("tv"),
			},
			invert: true,
			md:     metadata.Pairs("th", ""),
			want:   true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hsm := NewHeaderStringMatcher(test.key, test.sm, HeaderMatcherOptions{Invert: test.invert})
			if got := hsm.Match(test.md); got != test.want {
				t.Errorf("match() = %v, want %v", got, test.want)
			}
		})
	}
}
