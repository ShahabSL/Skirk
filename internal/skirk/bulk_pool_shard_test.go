package skirk

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBulkMediaPoolSizeDefaultsOff(t *testing.T) {
	cfg := &Config{Secret: strings.Repeat("a", 64)}
	cfg.ApplyDefaults()
	if cfg.Drive.BulkMediaPoolSize != 0 {
		t.Fatalf("bulk_media_pool_size default=%d, want 0", cfg.Drive.BulkMediaPoolSize)
	}
}

func TestBulkMediaPoolSizeValidation(t *testing.T) {
	for _, tc := range []struct {
		size    int
		wantErr bool
	}{
		{-1, true},
		{0, false},
		{1, false},
		{4, false},
		{8, false},
		{9, true},
	} {
		cfg := &Config{Secret: strings.Repeat("a", 64), Drive: DriveConfig{BulkMediaPoolSize: tc.size}}
		cfg.ApplyDefaults()
		err := cfg.Validate()
		if (err != nil) != tc.wantErr {
			t.Fatalf("size=%d err=%v wantErr=%t", tc.size, err, tc.wantErr)
		}
	}
}

func TestBulkMediaPoolSizeOneCreatesSingleIsolatedPool(t *testing.T) {
	route := RouteConfig{Mode: "google_front_pinned", GoogleIP: "216.239.38.120", TimeoutSeconds: 45}
	primary := NewGoogleHTTPClient(route)
	store := NewDriveStoreWithTokenSource(primary, NewAccessTokenSource(AuthConfig{AccessToken: "test-token"}, route), DriveConfig{
		BulkMediaPoolSize: 1,
	})
	if len(store.bulkMediaPool) != 1 {
		t.Fatalf("bulkMediaPool len=%d, want 1", len(store.bulkMediaPool))
	}
	if store.bulkMediaPool[0] == nil || store.bulkMediaPool[0] == primary ||
		store.normalUploadHTTP != store.bulkMediaPool[0] || store.normalDownloadHTTP != store.bulkMediaPool[0] ||
		store.bulkMediaPool[0].route != route {
		t.Fatal("bulk_media_pool_size=1 did not create an isolated same-route bulk pool")
	}
}

func TestDriveShardedBulkMediaPoolRoundRobinsAndKeepsControlIsolated(t *testing.T) {
	route := RouteConfig{Mode: "google_front_pinned", GoogleIP: "216.239.38.120", TimeoutSeconds: 45}
	checkHeaders := func(pool string, req *http.Request) error {
		if req.URL.Host != "www.google.com" || req.Host != "www.googleapis.com" ||
			req.Header.Get("Authorization") != "Bearer test-token" ||
			req.Header.Get("X-Goog-User-Project") != "test-quota-project" {
			return fmt.Errorf("%s lost route, identity, or quota header", pool)
		}
		return nil
	}
	var controlHits atomic.Int64
	ordinary := &GoogleHTTPClient{route: route, client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := checkHeaders("control", req); err != nil {
			return nil, err
		}
		controlHits.Add(1)
		if req.Method == http.MethodPost {
			upload, err := captureDriveUpload(req)
			if err != nil {
				return nil, err
			}
			return stringResponse(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":%q,"size":%q}`, upload.id, upload.name, fmt.Sprint(len(upload.data)))), nil
		}
		if req.URL.Query().Get("alt") == "media" {
			return stringResponse(http.StatusOK, "priority-media"), nil
		}
		return stringResponse(http.StatusOK, `{"files":[]}`), nil
	})}}
	store := NewDriveStoreWithTokenSource(ordinary, NewAccessTokenSource(AuthConfig{AccessToken: "test-token"}, route), DriveConfig{
		QuotaProject:      "test-quota-project",
		BulkMediaPoolSize: 4,
	})
	if len(store.bulkMediaPool) != 4 {
		t.Fatalf("bulkMediaPool len=%d, want 4", len(store.bulkMediaPool))
	}
	shardHits := make([]atomic.Int64, 4)
	for i := range store.bulkMediaPool {
		idx := i
		if store.bulkMediaPool[idx] == ordinary || store.bulkMediaPool[idx].route != route {
			t.Fatalf("shard %d did not isolate same-route client", idx)
		}
		client := &GoogleHTTPClient{route: route, client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if err := checkHeaders(fmt.Sprintf("shard-%d", idx), req); err != nil {
				return nil, err
			}
			shardHits[idx].Add(1)
			if req.Method == http.MethodPost {
				upload, err := captureDriveUpload(req)
				if err != nil {
					return nil, err
				}
				return stringResponse(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":%q,"size":%q}`, upload.id, upload.name, fmt.Sprint(len(upload.data)))), nil
			}
			return stringResponse(http.StatusOK, "bulk-media"), nil
		})}}
		store.bulkMediaPool[idx] = client
	}
	store.normalUploadHTTP = store.bulkMediaPool[0]
	store.normalDownloadHTTP = store.bulkMediaPool[0]

	ctx := context.Background()
	bulkPayload := bytes.Repeat([]byte{7}, driveUploadHedgeMinBytes)
	for i := 0; i < 4; i++ {
		if _, err := store.PutObjectWithID(ctx, fmt.Sprintf("bulk-%d", i), "muxv5/session/p1/normal", bulkPayload); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetNormalByID(ctx, fmt.Sprintf("bulk-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.PutObjectWithID(ctx, "prio-1", "muxv5/session/p0/prio", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetByID(ctx, "prio-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(ctx, "muxv5/session/"); err != nil {
		t.Fatal(err)
	}
	for i := range shardHits {
		if got := shardHits[i].Load(); got != 2 {
			t.Fatalf("shard %d hits=%d, want 2 (1 upload + 1 download)", i, got)
		}
	}
	if got := controlHits.Load(); got != 3 {
		t.Fatalf("control hits=%d, want 3 (priority put + priority get + list)", got)
	}
	quota := store.QuotaSnapshot()
	if quota.Ops["upload"].Calls != 5 || quota.Ops["download"].Calls != 5 || quota.Ops["list"].Calls != 1 {
		t.Fatalf("shared quota accounting lost operations: %#v", quota.Ops)
	}
}

func TestBulkMediaPoolShardsH3ProxyStaysOnSelectedFront(t *testing.T) {
	route := RouteConfig{Mode: "google_front_h3_pinned", Proxy: "socks5h://127.0.0.1:11093", GoogleIP: "216.239.38.120"}
	primary := NewGoogleHTTPClient(route)
	store := NewDriveStoreWithTokenSource(primary, NewAccessTokenSource(AuthConfig{AccessToken: "test-token"}, route), DriveConfig{
		BulkMediaPoolSize: 3,
	})
	if len(store.bulkMediaPool) != 3 {
		t.Fatalf("bulkMediaPool len=%d, want 3", len(store.bulkMediaPool))
	}
	for i, shard := range store.bulkMediaPool {
		if shard == nil || shard == primary || shard.route != primary.route {
			t.Fatalf("shard %d changed selected route or SOCKS proxy", i)
		}
		if _, ok := shard.client.Transport.(*googleH3FallbackTransport); ok {
			t.Fatalf("proxied shard %d attempted direct QUIC", i)
		}
	}
}

type closeIdleTrackingTransport struct {
	closed atomic.Int64
}

func (c *closeIdleTrackingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return stringResponse(http.StatusOK, "{}"), nil
}

func (c *closeIdleTrackingTransport) CloseIdleConnections() {
	c.closed.Add(1)
}

func TestRefreshNetworkPathClosesAllBulkPoolShards(t *testing.T) {
	trackers := make([]*closeIdleTrackingTransport, 4)
	clients := make([]*GoogleHTTPClient, 4)
	for i := range trackers {
		tr := &closeIdleTrackingTransport{}
		trackers[i] = tr
		clients[i] = &GoogleHTTPClient{client: &http.Client{Transport: tr}}
	}
	store := &DriveStore{
		http:          clients[0],
		bulkMediaPool: clients,
	}
	tunnel := &Tunnel{Data: store}
	tunnel.RefreshNetworkPath()
	for i, tr := range trackers {
		if got := tr.closed.Load(); got != 1 {
			t.Fatalf("shard %d CloseIdleConnections calls=%d, want 1", i, got)
		}
	}
}
