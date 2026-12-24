/*
 *
 * Copyright 2026 gRPC authors.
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

package jsonutil

import (
	"strings"
	"testing"
)

func TestCheckDuplicateKeys(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string // Empty if no error is expected.
	}{
		{name: "scalar", data: `1`},
		{name: "empty object", data: `{}`},
		{name: "empty array", data: `[]`},
		{name: "distinct keys", data: `{"a": 1, "b": {"c": [1, {"d": null}]}}`},
		{name: "same key at different depths", data: `{"a": {"a": [{"a": 1}]}}`},
		{name: "same key in sibling objects", data: `[{"a": 1}, {"a": 2}]`},
		{name: "value equal to key", data: `{"a": "b", "b": "a"}`},
		{name: "number out of float64 range", data: `{"a": 1e999}`},
		{name: "keys differ in case", data: `{"a": 1, "A": 2}`},
		{name: "top level", data: `{"a": 1, "b": 2, "a": 3}`, wantErr: `duplicate key "a"`},
		{name: "nested in object", data: `{"a": {"b": 1, "b": 1}}`, wantErr: `duplicate key "b"`},
		{name: "nested in array", data: `[[], [{"b": 1, "b": {}}]]`, wantErr: `duplicate key "b"`},
		{name: "after nested value", data: `{"a": {"b": [1]}, "a": 1}`, wantErr: `duplicate key "a"`},
		{name: "escaped", data: `{"a": 1, "\u0061": 2}`, wantErr: `duplicate key "a"`},
		{name: "empty key", data: `{"": 1, "": 2}`, wantErr: `duplicate key ""`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := CheckDuplicateKeys([]byte(test.data))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckDuplicateKeys(%s) = %v, want nil", test.data, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("CheckDuplicateKeys(%s) = %v, want error containing %q", test.data, err, test.wantErr)
			}
		})
	}
}
