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

// Package jsonutil contains helpers for reading JSON.
package jsonutil

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// CheckDuplicateKeys returns an error if any object in data, at any depth, has
// the same key more than once. The encoding/json package does not report such
// keys: the last value replaces, or is merged into, the earlier ones.
//
// The caller must have checked that data starts with a valid JSON value, for
// example by unmarshaling it. Anything after that value is ignored.
func CheckDuplicateKeys(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber() // Accept numbers that do not fit in a float64.
	return checkValue(d)
}

// checkValue reads one JSON value from d.
func checkValue(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		// Not an object or an array, so there is nothing nested in it.
		return nil
	}
	keys := make(map[string]bool)
	for d.More() {
		if delim == '{' {
			token, err := d.Token()
			if err != nil {
				return err
			}
			key := token.(string) // Object keys are always strings.
			if keys[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			keys[key] = true
		}
		if err := checkValue(d); err != nil {
			return err
		}
	}
	_, err = d.Token() // Closing delimiter.
	return err
}
