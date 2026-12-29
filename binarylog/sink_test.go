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

package binarylog_test

import (
	"path/filepath"
	"testing"

	"google.golang.org/grpc/binarylog"
)

// TestNewTempFileSinkUsesOSTempDir verifies that NewTempFileSink creates its
// file in os.TempDir() (honoring $TMPDIR on Unix and %TEMP%/%TMP% on
// Windows), rather than in a hardcoded "/tmp" directory, which does not
// exist on Windows by default (#9747).
func TestNewTempFileSinkUsesOSTempDir(t *testing.T) {
	dir := t.TempDir()
	// os.TempDir() consults $TMPDIR on Unix and %TEMP%/%TMP% on Windows.
	t.Setenv("TMPDIR", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMP", dir)

	sink, err := binarylog.NewTempFileSink()
	if err != nil {
		t.Fatalf("NewTempFileSink() failed: %v", err)
	}
	defer sink.Close()

	matches, err := filepath.Glob(filepath.Join(dir, "grpcgo_binarylog_*.txt"))
	if err != nil {
		t.Fatalf("Glob failed: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected temp file created in %q, got matches %v", dir, matches)
	}
}
