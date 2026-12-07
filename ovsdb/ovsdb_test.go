// SPDX-License-Identifier: Apache-2.0

package ovsdb

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/openstack-k8s-operators/openstack-network-exporter/config"
	"github.com/openstack-k8s-operators/openstack-network-exporter/ovsdb/ovs"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/database/inmemory"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/server"
)

func startOVSServer(t *testing.T, path string) {
	t.Helper()
	clientModel, err := ovs.FullDatabaseModel()
	if err != nil {
		t.Fatal(err)
	}
	logger := logr.Discard()
	db := inmemory.NewDatabase(map[string]model.ClientDBModel{"Open_vSwitch": clientModel}, &logger)
	dbModel, errs := model.NewDatabaseModel(ovs.Schema(), clientModel)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	srv, err := server.NewOvsdbServer(db, &logger, dbModel)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	go func() { _ = srv.Serve("unix", path) }()
	waitFor(t, 2*time.Second, "the OVS server", srv.Ready)
}

func configureOVSClient(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("OPENSTACK_NETWORK_EXPORTER_OVS_RUNDIR", dir)
	if err := config.Parse(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ovsdbLock.Lock()
		defer ovsdbLock.Unlock()
		if ovsdbConn != nil {
			ovsdbConn.Close()
			ovsdbConn = nil
		}
	})
}

func listBridges() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var bridges []ovs.Bridge
	return List(ctx, &bridges)
}

func TestOVSReconnectAfterServerRestart(t *testing.T) {
	dir := t.TempDir()
	backend := filepath.Join(dir, "backend.sock")
	startOVSServer(t, backend)
	sock := filepath.Join(dir, "db.sock")
	proxy := startProxy(t, sock, backend)
	t.Cleanup(func() { proxy.stop() })
	configureOVSClient(t, dir)
	if err := listBridges(); err != nil {
		t.Fatal(err)
	}

	for restart := 0; restart < 2; restart++ {
		proxy.stop()
		waitFor(t, 3*time.Second, "calls to fail while OVSDB is down", func() bool {
			return listBridges() != nil
		})

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		started := time.Now()
		var bridges []ovs.Bridge
		err := List(ctx, &bridges)
		cancel()
		if err == nil || time.Since(started) > time.Second {
			t.Fatalf("transaction did not respect its context while OVSDB was down: %v", err)
		}

		proxy = startProxy(t, sock, backend)
		waitFor(t, 5*time.Second, "List to recover after OVSDB restarts", func() bool {
			return listBridges() == nil
		})
		ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		var vswitch ovs.OpenvSwitch
		err = Get(ctx, &vswitch)
		cancel()
		if !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("Get did not reach the restarted empty database: %v", err)
		}
	}
}

func TestOVSConnectAfterInitialFailure(t *testing.T) {
	dir := t.TempDir()
	backend := filepath.Join(dir, "backend.sock")
	startOVSServer(t, backend)
	var proxy *socketProxy
	t.Cleanup(func() {
		if proxy != nil {
			proxy.stop()
		}
	})
	configureOVSClient(t, dir)
	if err := listBridges(); err == nil {
		t.Fatal("expected an initial connection error while db.sock is absent")
	}
	proxy = startProxy(t, filepath.Join(dir, "db.sock"), backend)
	if err := listBridges(); err != nil {
		t.Fatalf("initial failed dial prevented a later connection: %v", err)
	}
}

func TestOVSReconnectRespectsContext(t *testing.T) {
	for name, query := range map[string]func(context.Context) error{
		"Get": func(ctx context.Context) error {
			var vswitch ovs.OpenvSwitch
			return Get(ctx, &vswitch)
		},
		"List": func(ctx context.Context) error {
			var bridges []ovs.Bridge
			return List(ctx, &bridges)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			backend := filepath.Join(dir, "backend.sock")
			startOVSServer(t, backend)
			sock := filepath.Join(dir, "db.sock")
			proxy := startProxy(t, sock, backend)
			t.Cleanup(func() { proxy.stop() })
			configureOVSClient(t, dir)
			if err := listBridges(); err != nil {
				t.Fatal(err)
			}
			proxy.stop()
			waitFor(t, 3*time.Second, "the OVS connection to fail", func() bool {
				return listBridges() != nil
			})

			listener, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			var conn net.Conn
			defer func() {
				listener.Close()
				if conn != nil {
					conn.Close()
				}
				proxy = startProxy(t, sock, backend)
				waitFor(t, 5*time.Second, "OVSDB to recover before cleanup", func() bool {
					return listBridges() == nil
				})
			}()
			accepted := make(chan net.Conn, 1)
			go func() {
				if connection, err := listener.Accept(); err == nil {
					accepted <- connection
				}
			}()
			select {
			case conn = <-accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("the OVS client did not attempt to reconnect")
			}

			// The peer accepts but never replies to the reconnect handshake.
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			err = query(ctx)
			if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
				t.Errorf("%s took %s for a 100ms context deadline", name, elapsed)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected a context deadline error, got %v", err)
			}
		})
	}
}

func TestSplitEndpoints(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		want     []string
	}{
		{"empty", "", nil},
		{"single", "ssl:10.0.0.1:6642", []string{"ssl:10.0.0.1:6642"}},
		{"comma separated", "ssl:a:6642,ssl:b:6642", []string{"ssl:a:6642", "ssl:b:6642"}},
		{"spaces after commas", "ssl:a:6642, ssl:b:6642", []string{"ssl:a:6642", "ssl:b:6642"}},
		{"trailing comma", "ssl:a:6642,", []string{"ssl:a:6642"}},
		{"empty entries", "ssl:a:6642,,ssl:b:6642", []string{"ssl:a:6642", "ssl:b:6642"}},
		{"ipv6", "ssl:[fd00::1]:6642", []string{"ssl:[fd00::1]:6642"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitEndpoints(tt.endpoint); !slices.Equal(got, tt.want) {
				t.Errorf("splitEndpoints(%q) = %v, want %v", tt.endpoint, got, tt.want)
			}
		})
	}
}
