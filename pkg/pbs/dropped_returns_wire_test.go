package pbs_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"

	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/client"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/access"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/admin"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/config"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/nodes"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/pull"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/status"
	"github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/pbs/tape"
)

const wireUPID = `"UPID:pbs:00000A1B:00001234:00000001:66000000:syncjob:s1:root@pam:"`

// newWireClient starts a server that answers every request with data in the
// API envelope and returns a PBS client pointed at it.
func newWireClient(t *testing.T, data string) client.Client { //nolint:ireturn // mirrors pbs.NewClient's return type
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	}))
	t.Cleanup(srv.Close)

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse server port: %v", err)
	}

	cli, err := pbs.NewClient(client.Options{
		Host: parsed.Hostname(), Port: port, Protocol: "http", APIToken: "wire@pbs!tok:secret",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	return cli
}

// droppedReturn is one call and the data its response must carry.
type droppedReturn struct {
	name, data string
	call       func(ctx context.Context, cli client.Client) (any, error)
}

func droppedScalars() []droppedReturn {
	return []droppedReturn{
		{"pull task", wireUPID, func(ctx context.Context, cli client.Client) (any, error) {
			return pull.New(cli).Pull(ctx, nil)
		}},
		{"sync job task", wireUPID, func(ctx context.Context, cli client.Client) (any, error) {
			return admin.New(cli).CreateSyncRun(ctx, "s1")
		}},
		{"network reload task", wireUPID, func(ctx context.Context, cli client.Client) (any, error) {
			return nodes.New(cli).UpdateNetwork(ctx, "pbs")
		}},
		{"snapshot notes", `"first line\nsecond line"`, func(ctx context.Context, cli client.Client) (any, error) {
			return admin.New(cli).ListDatastoreNotes(ctx, "ds", nil)
		}},
		{"snapshot not protected", `false`, func(ctx context.Context, cli client.Client) (any, error) {
			return admin.New(cli).ListDatastoreProtected(ctx, "ds", nil)
		}},
		{"media status", `"writable"`, func(ctx context.Context, cli client.Client) (any, error) {
			return tape.New(cli).ListMediaListStatus(ctx, "uuid")
		}},
	}
}

func droppedLists() []droppedReturn {
	return []droppedReturn{
		{"node rrd", `[{"cpu":0.25,"time":1766534400}]`, func(ctx context.Context, cli client.Client) (any, error) {
			return nodes.New(cli).ListRrd(ctx, "pbs", nil)
		}},
		{"task log", `[{"n":1,"t":"TASK OK"}]`, func(ctx context.Context, cli client.Client) (any, error) {
			return nodes.New(cli).ListTasksLog(ctx, "pbs", "UPID:x", nil)
		}},
		{"nodes", `[{"node":"pbs"}]`, func(ctx context.Context, cli client.Client) (any, error) {
			return nodes.New(cli).ListNodes(ctx)
		}},
	}
}

func droppedObjects() []droppedReturn {
	return []droppedReturn{
		{"active operations", `{"read":1,"write":2}`, func(ctx context.Context, cli client.Client) (any, error) {
			return admin.New(cli).ListDatastoreActiveOperations(ctx, "ds")
		}},
		{"deleted namespace", `{"protected-snapshots":1,"removed-groups":2,"removed-snapshots":3}`,
			func(ctx context.Context, cli client.Client) (any, error) {
				return admin.New(cli).DeleteDatastoreNamespace(ctx, "ds", nil)
			}},
		{"encryption key", `{"created":"2026-12-24T00:00:00Z","data":"AAAA","kdf":null,"modified":"2026-12-24T00:00:00Z"}`,
			func(ctx context.Context, cli client.Client) (any, error) {
				return config.New(cli).CreateEncryptionKeys(ctx, nil)
			}},
		{"service state", `{"desc":"d","name":"cron","service":"cron","state":"running","unit-state":"enabled"}`,
			func(ctx context.Context, cli client.Client) (any, error) {
				return nodes.New(cli).ListServicesState(ctx, "pbs", "cron")
			}},
		{"metrics", `{"data":[{"id":"host","metric":"cpu","timestamp":1,"type":"gauge","value":0.5}]}`,
			func(ctx context.Context, cli client.Client) (any, error) {
				return status.New(cli).ListMetrics(ctx, nil)
			}},
	}
}

// TestDroppedReturns_ReachCaller proves that calls whose spec entry says null
// hand the server's data to the caller. Each response goes in as the JSON
// that the proxmox-backup handler sends and must come out unchanged.
func TestDroppedReturns_ReachCaller(t *testing.T) {
	t.Parallel()

	tests := slices.Concat(droppedScalars(), droppedLists(), droppedObjects())

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, err := tc.call(t.Context(), newWireClient(t, tc.data))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}

			if string(got) != tc.data {
				t.Errorf("result = %s, want %s", got, tc.data)
			}
		})
	}
}

// TestTfaEntry_OmittedFieldsStayNil covers the two TFA fields the server
// leaves out: an empty description, and enable when the entry is enabled.
func TestTfaEntry_OmittedFieldsStayNil(t *testing.T) {
	t.Parallel()

	cli := newWireClient(t, `{"type":"totp","id":"e1","created":1766534400}`)

	entry, err := access.New(cli).GetTfa2(t.Context(), "u@pbs", "e1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.Id != "e1" || entry.Type != "totp" || entry.Description != nil || entry.Enable != nil {
		t.Errorf("entry = %+v, want id e1, type totp, and nil Description and Enable", entry)
	}
}

// TestServiceState_AcceptsNull covers a unit systemd knows nothing about,
// for which the server answers null.
func TestServiceState_AcceptsNull(t *testing.T) {
	t.Parallel()

	_, err := nodes.New(newWireClient(t, `null`)).ListServicesState(t.Context(), "pbs", "cron")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
