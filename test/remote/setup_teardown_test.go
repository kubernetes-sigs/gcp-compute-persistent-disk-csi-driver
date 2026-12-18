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

package remote

import (
	"context"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	csipb "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type fakeNodeServer struct {
	csipb.UnimplementedNodeServer
	nodeID       string
	failFirst    int32
	nodeGetCalls atomic.Int32
}

func (f *fakeNodeServer) NodeGetInfo(_ context.Context, _ *csipb.NodeGetInfoRequest) (*csipb.NodeGetInfoResponse, error) {
	call := f.nodeGetCalls.Add(1)
	if call <= f.failFirst {
		return nil, status.Error(codes.Unavailable, "driver starting")
	}
	return &csipb.NodeGetInfoResponse{NodeId: f.nodeID}, nil
}

func startFakeNodeServer(t *testing.T, srv *fakeNodeServer) (string, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	grpcServer := grpc.NewServer()
	csipb.RegisterNodeServer(grpcServer, srv)
	go func() {
		_ = grpcServer.Serve(l)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		_ = l.Close()
	})
	addr := l.Addr().(*net.TCPAddr)
	return l.Addr().String(), strconv.Itoa(addr.Port)
}

func TestSSHTunnelArgs(t *testing.T) {
	args := sshTunnelArgs("41234", "41234", "prow@1.2.3.4", "/tmp/id_rsa")
	joined := strings.Join(args, " ")

	if !strings.Contains(joined, "-o ExitOnForwardFailure=yes") {
		t.Errorf("sshTunnelArgs() = %q, want -o ExitOnForwardFailure=yes", joined)
	}
	if !strings.Contains(joined, "-L 127.0.0.1:41234:127.0.0.1:41234") {
		t.Errorf("sshTunnelArgs() = %q, want -L 127.0.0.1:41234:127.0.0.1:41234", joined)
	}
	if !slices.Contains(args, "-nNT") {
		t.Errorf("sshTunnelArgs() = %v, want -nNT", args)
	}
	if args[len(args)-1] != "prow@1.2.3.4" {
		t.Errorf("sshTunnelArgs() target = %q, want %q", args[len(args)-1], "prow@1.2.3.4")
	}
}

func newTestCSIClient(t *testing.T, endpoint string) *CsiClient {
	t.Helper()
	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient(%q) failed: %v", endpoint, err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})
	return &CsiClient{
		conn:       conn,
		nodeClient: csipb.NewNodeClient(conn),
		endpoint:   endpoint,
	}
}

func TestCloseConnNilSafe(t *testing.T) {
	client := CreateCSIClient("127.0.0.1:0")
	if err := client.CloseConn(); err != nil {
		t.Fatalf("CloseConn() on unconnected client = %v, want nil", err)
	}
}

func TestVerifyNodeConnection(t *testing.T) {
	t.Run("retries transient startup errors and succeeds on matching node ID", func(t *testing.T) {
		const wantNodeID = "projects/p/zones/us-east4-a/instances/vm-a"
		srv := &fakeNodeServer{nodeID: wantNodeID, failFirst: 2}
		endpoint, port := startFakeNodeServer(t, srv)
		client := newTestCSIClient(t, endpoint)

		if err := verifyNodeConnection(t.Context(), client, wantNodeID, port, 10*time.Millisecond, 5*time.Second); err != nil {
			t.Fatalf("verifyNodeConnection() = %v, want nil", err)
		}
		if got := srv.nodeGetCalls.Load(); got != 3 {
			t.Errorf("NodeGetInfo call count = %d, want 3", got)
		}
	})

	t.Run("fails immediately when tunnel connects to a different node", func(t *testing.T) {
		const (
			wantNodeID  = "projects/p/zones/us-east4-a/instances/vm-a"
			otherNodeID = "projects/p/zones/us-east4-c/instances/vm-c"
		)
		srv := &fakeNodeServer{nodeID: otherNodeID}
		endpoint, port := startFakeNodeServer(t, srv)
		client := newTestCSIClient(t, endpoint)

		err := verifyNodeConnection(t.Context(), client, wantNodeID, port, 10*time.Millisecond, 5*time.Second)
		if err == nil {
			t.Fatalf("verifyNodeConnection() = nil, want node ID mismatch error")
		}
		if !strings.Contains(err.Error(), otherNodeID) || !strings.Contains(err.Error(), wantNodeID) {
			t.Errorf("verifyNodeConnection() error = %q, want both %q and %q", err.Error(), otherNodeID, wantNodeID)
		}
		if got := srv.nodeGetCalls.Load(); got != 1 {
			t.Errorf("NodeGetInfo call count = %d, want 1 (must fail fast on mismatch)", got)
		}
	})
}
