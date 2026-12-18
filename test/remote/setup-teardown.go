/*
Copyright 2018 The Kubernetes Authors.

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
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	LvmCleanupScript = "lvm-cleanup.sh"

	nodeVerifyPollInterval = 2 * time.Second
	nodeVerifyTimeout      = 2 * time.Minute
	nodeVerifyRPCTimeout   = 10 * time.Second
)

// TestContext holds the CSI Client handle to a remotely connected Driver
// as well as a handle to the Instance that the driver is running on
type TestContext struct {
	Instance  *InstanceInfo
	Client    *CsiClient
	TestZones []string
	proc      *processes
}

// ClientConfig contains all the parameters required to package a new
// driver and run it remotely on a GCE Instance
type ClientConfig struct {
	// Absolute path of the package
	PkgPath string
	// Absolute path of the driver binary to copy remotely
	BinPath string
	// Path on remote instance workspace
	WorkspaceDir string
	// Command to run on remote instance to start the driver
	RunDriverCmd string
	// Port to use as SSH tunnel on both remote and local side.
	Port string
}

type processes struct {
	sshTunnel    int
	remoteDriver int
}

// SetupInstance sets up the specified GCE Instance for E2E testing and returns a handle to the instance object for future use.
func SetupInstance(cfg InstanceConfig) (*InstanceInfo, error) {
	// Create the instance in the requisite zone
	instance := &InstanceInfo{
		cfg: cfg,
	}

	err := instance.CreateOrGetInstance()
	if err != nil {
		return nil, err
	}
	return instance, nil
}

// SetupNewDriverAndClient gets the driver binary, runs it on the provided instance and connects
// a CSI client to it through SHH tunnelling. It returns a TestContext with both a handle to the instance
// that the driver is on and the CSI Client object to make CSI calls to the remote driver.
func SetupNewDriverAndClient(instance *InstanceInfo, config *ClientConfig) (*TestContext, error) {
	archiveName := fmt.Sprintf("e2e_driver_binaries_%s.tar.gz", uuid.NewUUID())
	archivePath, err := CreateDriverArchive(archiveName, instance.cfg.Architecture, config.PkgPath, config.BinPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create driver archive: %v", err.Error())
	}
	defer func() {
		err = os.Remove(archivePath)
		if err != nil {
			klog.Warningf("Failed to remove archive file %s: %v", archivePath, err)
		}
	}()

	// Copy dependencies
	_, _ = instance.SSH("apt-get", "update")
	output, err := instance.SSH("apt-get", "install", "-y", "mdadm", "lvm2", "psmisc")
	if err != nil {
		return nil, fmt.Errorf("failed to install dependencies. Output: %v, error: %w", output, err)
	}

	lvmCleanupPath := filepath.Join(config.PkgPath, "test/e2e/utils", LvmCleanupScript)
	if output, err := runSSHCommand("scp", lvmCleanupPath, fmt.Sprintf("%s:/tmp/", instance.GetSSHTarget())); err != nil {
		return nil, fmt.Errorf("failed to install lvm cleanup script. Output: %v, error: %w", output, err)
	}

	// Upload archive to instance and run binaries
	driverPID, err := instance.UploadAndRun(archivePath, config.WorkspaceDir, config.RunDriverCmd)
	if err != nil {
		return nil, fmt.Errorf("failed to upload and run driver: %v", err.Error())
	}

	// Create an SSH tunnel from port to port
	sshPID, err := instance.CreateSSHTunnel(config.Port, config.Port)
	if err != nil {
		return nil, fmt.Errorf("SSH Tunnel pid %v encountered error: %v", sshPID, err.Error())
	}

	cleanupTunnel := func() {
		if proc, findErr := os.FindProcess(sshPID); findErr == nil {
			_ = proc.Kill()
		}
	}

	client := CreateCSIClient(fmt.Sprintf("127.0.0.1:%s", config.Port))
	err = client.AssertCSIConnection()
	if err != nil {
		_ = client.CloseConn()
		cleanupTunnel()
		return nil, fmt.Errorf("asserting csi connection failed with: %v", err.Error())
	}
	if err := verifyNodeConnection(context.Background(), client, instance.GetNodeID(), config.Port, nodeVerifyPollInterval, nodeVerifyTimeout); err != nil {
		_ = client.CloseConn()
		cleanupTunnel()
		return nil, err
	}

	return &TestContext{
		Instance: instance,
		Client:   client,
		proc: &processes{
			sshTunnel:    sshPID,
			remoteDriver: driverPID,
		},
	}, nil
}

// verifyNodeConnection waits for the tunneled CSI driver to answer NodeGetInfo
// and verifies it matches expectedNodeID, failing fast if a port collision
// routed the client to a different instance.
func verifyNodeConnection(ctx context.Context, client *CsiClient, expectedNodeID, port string, pollInterval, timeout time.Duration) error {
	var lastErr error
	var mismatchErr error
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(pollCtx context.Context) (bool, error) {
		rpcCtx, cancel := context.WithTimeout(pollCtx, nodeVerifyRPCTimeout)
		defer cancel()
		resp, err := client.NodeGetInfoWithContext(rpcCtx)
		if err != nil {
			lastErr = err
			klog.V(4).Infof("Waiting for CSI node %q on port %s: %v", expectedNodeID, port, err)
			return false, nil
		}
		if got := resp.GetNodeId(); got != expectedNodeID {
			mismatchErr = fmt.Errorf("CSI tunnel on port %s connected to node %q, expected %q", port, got, expectedNodeID)
			return false, mismatchErr
		}
		return true, nil
	})
	if mismatchErr != nil {
		return mismatchErr
	}
	if err != nil {
		return fmt.Errorf("CSI driver on node %q (port %s) failed NodeGetInfo check: %w (last error: %v)", expectedNodeID, port, err, lastErr)
	}
	return nil
}

// TeardownDriverAndClient closes the CSI Client connection, closes the SSH tunnel
// Kills the driver process on the GCE instance, and cleans up the remote driver workspace
func TeardownDriverAndClient(context *TestContext) error {
	// Close the client connection
	err := context.Client.CloseConn()
	if err != nil {
		return fmt.Errorf("failed to close CSI Client connection: %v", err.Error())
	}
	// Close the SSH tunnel
	proc, err := os.FindProcess(context.proc.sshTunnel)
	if err != nil {
		return fmt.Errorf("unable to find process for ssh tunnel %v: %v", context.proc.sshTunnel, err.Error())
	}
	if err = proc.Kill(); err != nil {
		return fmt.Errorf("failed to kill ssh tunnel process %v: %v", context.proc.sshTunnel, err.Error())
	}

	// Kill the driver process on remote
	cmd := fmt.Sprintf("kill %v", context.proc.remoteDriver)
	output, err := context.Instance.SSH(cmd)
	if err != nil {
		return fmt.Errorf("failed to kill driver on remote instance, got output %s: %v", output, err.Error())
	}

	return nil
}
