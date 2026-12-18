/*
Copyright 2026 The Kubernetes Authors.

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

package utils

import (
	"net"
	"strconv"
	"sync"
	"testing"
)

func TestAllocatePortUniqueConcurrently(t *testing.T) {
	const workers = 64
	results := make(chan string, workers)
	errs := make(chan error, workers)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			port, err := allocatePort()
			if err != nil {
				errs <- err
				return
			}
			results <- port
		}()
	}
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("allocatePort() returned unexpected error: %v", err)
	}

	seen := make(map[int]bool, workers)
	for portStr := range results {
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("allocatePort() returned non-numeric port %q: %v", portStr, err)
		}
		if port < 1 || port > 65535 {
			t.Fatalf("allocatePort() returned out-of-range port %d", port)
		}
		if seen[port] {
			t.Fatalf("allocatePort() returned duplicate port %d", port)
		}
		seen[port] = true
	}
	if len(seen) != workers {
		t.Fatalf("got %d unique ports, want %d", len(seen), workers)
	}
}

func TestAllocatePortSkipsInUsePort(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer func() {
		_ = l.Close()
	}()
	occupied := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)

	for range 32 {
		port, err := allocatePort()
		if err != nil {
			t.Fatalf("allocatePort() failed: %v", err)
		}
		if port == occupied {
			t.Fatalf("allocatePort() returned occupied port %s", occupied)
		}
	}
}
