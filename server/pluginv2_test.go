// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/mattermost/mattermost/server/public/pluginv2"
	pb "github.com/mattermost/mattermost/server/public/pluginv2/proto/v2"
	sdktest "github.com/mattermost/mattermost/server/public/pluginv2/testing"
)

type channelExportTestGateway struct {
	*sdktest.FakeGateway
	hasPermCalls atomic.Int64
	allowSysPerm atomic.Bool
}

func newChannelExportTestGateway(t *testing.T) *channelExportTestGateway {
	t.Helper()
	fg, err := sdktest.NewFakeGateway()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fg.Close() })

	fg.SetPluginConfig(map[string]any{
		"EnableAdminRestrictions": false,
		"MaxFileSize":             1048576,
	})
	fg.SiteConfig = &pb.SiteConfigResponse{
		SiteUrl:               "https://mm.example.com",
		MaxFileSize:           1048576,
		EnableFileAttachments: true,
		ShowEmailAddress:      true,
	}
	fg.License = &pb.LicenseResponse{Id: "lic-1", SkuShortName: "enterprise", Licensed: true}
	fg.ServerVersion = "12.0.0"
	fg.DefaultAllowPermissions = true

	fg.SeedChannel(&pluginv2.Channel{ID: "chan-1", TeamID: "team-1", Type: "O", Name: "town-square", DisplayName: "Town Square"})
	fg.SeedUser(&pluginv2.User{ID: "user-1", Username: "alice", Email: "alice@example.com"})
	fg.SeedPost(&pluginv2.Post{ID: "post-1", ChannelID: "chan-1", UserID: "user-1", Message: "hello export", CreateAt: 1700000000000})

	gw := &channelExportTestGateway{FakeGateway: fg}
	gw.allowSysPerm.Store(true)
	return gw
}

func (g *channelExportTestGateway) GetPostsForChannel(ctx context.Context, req *pb.GetPostsForChannelRequest) (*pb.PostsListResponse, error) {
	if req.GetPage() > 0 {
		return &pb.PostsListResponse{}, nil
	}
	return g.FakeGateway.GetPostsForChannel(ctx, req)
}

func (g *channelExportTestGateway) HasPermissionTo(_ context.Context, _ *pb.HasPermissionToRequest) (*pb.PermissionResponse, error) {
	g.hasPermCalls.Add(1)
	return &pb.PermissionResponse{Allowed: g.allowSysPerm.Load()}, nil
}

func startChannelExportTestGateway(t *testing.T, gw *channelExportTestGateway) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer()
	pb.RegisterCoreGatewayServiceServer(gs, gw)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() {
		gs.Stop()
		_ = lis.Close()
	})
	return lis.Addr().String()
}

func TestPluginV2_Startup_Command_And_HTTP(t *testing.T) {
	gw := newChannelExportTestGateway(t)
	gwAddr := startChannelExportTestGateway(t, gw)
	udsPath := pluginv2.SocketPathForPlugin(t.TempDir(), "channel-export")

	adapter := newPluginV2Adapter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan *pluginv2.Runtime, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- pluginv2.Run(ctx, adapter,
			pluginv2.WithRunConfig(pluginv2.RunConfig{
				PluginID:     manifest.Id,
				Mode:         pluginv2.ModeLocal,
				SocketPath:   udsPath,
				ProbeAddr:    "disabled",
				GatewayURL:   "http://" + gwAddr,
				DrainTimeout: 2 * time.Second,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnReady:      func(rt *pluginv2.Runtime) { readyCh <- rt },
			}),
		)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for plugin ready")
	}

	require.NotEmpty(t, gw.CallsFor("EnsureBotUser"))
	require.NotEmpty(t, gw.CallsFor("RegisterCommand"))

	cli := pluginv2.NewUDSClient(udsPath)
	defer func() { _ = cli.Close() }()

	ready, err := cli.CheckReady(context.Background())
	require.NoError(t, err)
	require.True(t, ready)

	// 1. ExecuteCommand (/export)
	cmdResp, err := cli.ExecuteCommand(context.Background(), &pluginv2.ExecuteCommandRequest{
		UserID:    "user-1",
		ChannelID: "chan-1",
		TeamID:    "team-1",
		Command:   "/export",
		SiteURL:   "https://mm.example.com",
	})
	require.NoError(t, err)
	require.Contains(t, cmdResp.Text, "Exporting ~town-square")

	require.Eventually(t, func() bool {
		return len(gw.CallsFor("UploadFile")) == 1 && len(gw.CallsFor("CreatePost")) == 1
	}, 3*time.Second, 20*time.Millisecond)

	// 2. ServeHTTP unauthorized without Mattermost-User-Id
	unauthResp, err := cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method:   http.MethodGet,
		Path:     "/api/v1/export",
		RawQuery: "channel_id=chan-1&format=csv",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// 3. ServeHTTP authorized CSV export (system permission via HasPermissionTo RPC)
	csvResp, err := cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method:   http.MethodGet,
		Path:     "/api/v1/export",
		RawQuery: "channel_id=chan-1&format=csv",
		UserID:   "user-1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, csvResp.StatusCode)
	require.Contains(t, string(csvResp.Body), "hello export")
	require.Contains(t, string(csvResp.Body), "alice@example.com")
	require.GreaterOrEqual(t, gw.hasPermCalls.Load(), int64(1))

	// 4. A user who is not an admin sees email addresses because the server shows them.
	gw.allowSysPerm.Store(false)
	csvResp, err = cli.ProxyHTTP(context.Background(), &pluginv2.HTTPProxyRequest{
		Method:   http.MethodGet,
		Path:     "/api/v1/export",
		RawQuery: "channel_id=chan-1&format=csv",
		UserID:   "user-1",
	})
	require.NoError(t, err)
	require.Contains(t, string(csvResp.Body), "alice@example.com")

	// 5. Graceful shutdown drains via OnShutdown and must not invoke OnDeactivate.
	_, implementsDeactivate := any(adapter).(pluginv2.Deactivator)
	require.False(t, implementsDeactivate)
	cancel()
	require.NoError(t, <-errCh)
}

func TestPluginV2_LoadsSettingsWhenOneHasTheWrongType(t *testing.T) {
	gw := newChannelExportTestGateway(t)
	gw.SetPluginConfig(map[string]any{"EnableAdminRestrictions": true, "MaxFileSize": -1})
	adapter := newPluginV2Adapter()
	adapter.SetRuntime(&pluginv2.Runtime{
		Gateway: pluginv2.NewInsecureGatewayClient(startChannelExportTestGateway(t, gw)),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	require.NoError(t, adapter.OnConfigurationChange(context.Background()))
	require.True(t, adapter.plugin.getConfiguration().EnableAdminRestrictions)
	require.Zero(t, adapter.plugin.getConfiguration().MaxFileSize)
}
