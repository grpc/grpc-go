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

package binarylog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewTempFileSinkUsesOSTempDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)

	sink, err := NewTempFileSink()
	if err != nil {
		t.Fatalf("NewTempFileSink() failed: %v", err)
	}
	var closed bool
	t.Cleanup(func() {
		if !closed {
			if err := sink.Close(); err != nil {
				t.Errorf("sink.Close() failed: %v", err)
			}
		}
	})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) failed: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "grpcgo_binarylog_") && strings.HasSuffix(entry.Name(), ".txt") {
			if err := sink.Close(); err != nil {
				t.Fatalf("sink.Close() failed: %v", err)
			}
			closed = true
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				t.Fatalf("os.Remove() failed: %v", err)
			}
			return
		}
	}
	t.Fatalf("expected binarylog temp file in %q, got entries: %v", dir, entries)
}
