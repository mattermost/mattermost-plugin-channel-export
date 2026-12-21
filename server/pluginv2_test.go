// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	pb "github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk/proto/v2"
)

type mockChannelExportGateway struct {
	pb.UnimplementedCoreGatewayServiceServer

	mu            sync.Mutex
	kv            map[string][]byte
	commands      []string
	uploadedFiles []string
	createdPosts  []*pb.CreatePostRequest
	botEnsured    bool
}

func newMockChannelExportGateway() *mockChannelExportGateway {
	return &mockChannelExportGateway{
		kv: make(map[string][]byte),
	}
}

func (m *mockChannelExportGateway) GetOwnPluginConfig(_ context.Context, _ *pb.GetOwnPluginConfigRequest) (*pb.GetOwnPluginConfigResponse, error) {
	raw, _ := json.Marshal(map[string]any{
		"EnableAdminRestrictions": false,
		"MaxFileSize":             1048576,
	})
	return &pb.GetOwnPluginConfigResponse{ConfigJson: raw}, nil
}

func (m *mockChannelExportGateway) GetConfig(_ context.Context, _ *pb.EmptyRequest) (*pb.SiteConfigResponse, error) {
	return &pb.SiteConfigResponse{
		SiteUrl:               "https://mm.example.com",
		MaxFileSize:           1048576,
		EnableFileAttachments: true,
	}, nil
}

func (m *mockChannelExportGateway) GetServerVersion(_ context.Context, _ *pb.EmptyRequest) (*pb.ServerVersionResponse, error) {
	return &pb.ServerVersionResponse{Version: "12.0.0"}, nil
}

func (m *mockChannelExportGateway) GetLicense(_ context.Context, _ *pb.EmptyRequest) (*pb.LicenseResponse, error) {
	return &pb.LicenseResponse{
		Id:           "lic-1",
		SkuShortName: "enterprise",
		Licensed:     true,
	}, nil
}

func (m *mockChannelExportGateway) EnsureBotUser(_ context.Context, _ *pb.EnsureBotUserRequest) (*pb.EnsureBotUserResponse, error) {
	m.mu.Lock()
	m.botEnsured = true
	m.mu.Unlock()
	return &pb.EnsureBotUserResponse{BotUserId: "bot-channelexport"}, nil
}

func (m *mockChannelExportGateway) RegisterCommand(_ context.Context, req *pb.CommandRegistration) (*pb.EmptyResponse, error) {
	m.mu.Lock()
	m.commands = append(m.commands, req.GetTrigger())
	m.mu.Unlock()
	return &pb.EmptyResponse{}, nil
}

func (m *mockChannelExportGateway) GetChannel(_ context.Context, req *pb.GetChannelRequest) (*pb.ChannelResponse, error) {
	return &pb.ChannelResponse{
		Id:          req.GetChannelId(),
		TeamId:      "team-1",
		Type:        "O",
		Name:        "town-square",
		DisplayName: "Town Square",
	}, nil
}

func (m *mockChannelExportGateway) GetDirectChannel(_ context.Context, _ *pb.GetDirectChannelRequest) (*pb.ChannelResponse, error) {
	return &pb.ChannelResponse{
		Id:   "dm-chan-1",
		Type: "D",
		Name: "user-1__bot-channelexport",
	}, nil
}

func (m *mockChannelExportGateway) GetUser(_ context.Context, req *pb.GetUserRequest) (*pb.UserResponse, error) {
	return &pb.UserResponse{
		Id:       req.GetUserId(),
		Username: "alice",
		Email:    "alice@example.com",
	}, nil
}

func (m *mockChannelExportGateway) HasPermissionToChannel(_ context.Context, _ *pb.HasPermissionToChannelRequest) (*pb.PermissionResponse, error) {
	return &pb.PermissionResponse{Allowed: true}, nil
}

func (m *mockChannelExportGateway) GetPostsForChannel(_ context.Context, req *pb.GetPostsForChannelRequest) (*pb.PostsListResponse, error) {
	if req.GetPage() > 0 {
		return &pb.PostsListResponse{}, nil
	}
	return &pb.PostsListResponse{
		Posts: []*pb.PostResponse{
			{
				Id:        "post-1",
				ChannelId: req.GetChannelId(),
				UserId:    "user-1",
				Message:   "hello export",
				CreateAt:  1700000000000,
			},
		},
	}, nil
}

func (m *mockChannelExportGateway) UploadFile(_ context.Context, req *pb.UploadFileRequest) (*pb.FileInfoResponse, error) {
	m.mu.Lock()
	m.uploadedFiles = append(m.uploadedFiles, req.GetFilename())
	m.mu.Unlock()
	return &pb.FileInfoResponse{
		Id:        "file-1",
		ChannelId: req.GetChannelId(),
		Name:      req.GetFilename(),
		Size:      int64(len(req.GetData())),
	}, nil
}

func (m *mockChannelExportGateway) CreatePost(_ context.Context, req *pb.CreatePostRequest) (*pb.PostResponse, error) {
	m.mu.Lock()
	m.createdPosts = append(m.createdPosts, req)
	m.mu.Unlock()
	return &pb.PostResponse{
		Id:        "dm-post-1",
		ChannelId: req.GetChannelId(),
		UserId:    req.GetUserId(),
		Message:   req.GetMessage(),
		FileIds:   req.GetFileIds(),
	}, nil
}

func (m *mockChannelExportGateway) KVCompareAndSet(_ context.Context, req *pb.KVCompareAndSetRequest) (*pb.KVCompareAndSetResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	cur, exists := m.kv[req.GetKey()]
	if !req.GetHasOldValue() {
		if exists {
			return &pb.KVCompareAndSetResponse{Swapped: false}, nil
		}
	} else if !exists || !bytes.Equal(cur, req.GetOldValue()) {
		return &pb.KVCompareAndSetResponse{Swapped: false}, nil
	}
	if req.GetDeleteOnMatch() {
		delete(m.kv, req.GetKey())
	} else {
		cp := make([]byte, len(req.GetNewValue()))
		copy(cp, req.GetNewValue())
		m.kv[req.GetKey()] = cp
	}
	return &pb.KVCompareAndSetResponse{Swapped: true}, nil
}

func (m *mockChannelExportGateway) KVDelete(_ context.Context, req *pb.KVDeleteRequest) (*pb.EmptyResponse, error) {
	m.mu.Lock()
	delete(m.kv, req.GetKey())
	m.mu.Unlock()
	return &pb.EmptyResponse{}, nil
}

func startMockChannelExportGateway(t *testing.T, gw *mockChannelExportGateway) string {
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
	gw := newMockChannelExportGateway()
	gwAddr := startMockChannelExportGateway(t, gw)
	udsPath := sdk.SocketPathForPlugin(t.TempDir(), "channel-export")

	adapter := newPluginV2Adapter()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan *sdk.Runtime, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- sdk.Run(ctx, adapter,
			sdk.WithRunConfig(sdk.RunConfig{
				PluginID:     manifest.Id,
				Mode:         sdk.ModeLocal,
				SocketPath:   udsPath,
				ProbeAddr:    "disabled",
				GatewayURL:   "http://" + gwAddr,
				DrainTimeout: 2 * time.Second,
				Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
				OnReady:      func(rt *sdk.Runtime) { readyCh <- rt },
			}),
		)
	}()

	select {
	case <-readyCh:
	case err := <-errCh:
		t.Fatalf("sdk.Run failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for plugin ready")
	}

	gw.mu.Lock()
	require.True(t, gw.botEnsured)
	require.Contains(t, gw.commands, "export")
	gw.mu.Unlock()

	cli := sdk.NewUDSClient(udsPath)
	defer func() { _ = cli.Close() }()

	ready, err := cli.CheckReady(context.Background())
	require.NoError(t, err)
	require.True(t, ready)

	// 1. ExecuteCommand (/export)
	cmdResp, err := cli.ExecuteCommand(context.Background(), &sdk.ExecuteCommandRequest{
		UserID:    "user-1",
		ChannelID: "chan-1",
		TeamID:    "team-1",
		Command:   "/export",
		SiteURL:   "https://mm.example.com",
	})
	require.NoError(t, err)
	require.Contains(t, cmdResp.Text, "Exporting ~town-square")

	require.Eventually(t, func() bool {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		return len(gw.uploadedFiles) == 1 && len(gw.createdPosts) == 1
	}, 3*time.Second, 20*time.Millisecond)

	// 2. ServeHTTP unauthorized without Mattermost-User-Id
	unauthResp, err := cli.ProxyHTTP(context.Background(), &sdk.HTTPProxyRequest{
		Method:   http.MethodGet,
		Path:     "/api/v1/export",
		RawQuery: "channel_id=chan-1&format=csv",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// 3. ServeHTTP authorized CSV export
	csvResp, err := cli.ProxyHTTP(context.Background(), &sdk.HTTPProxyRequest{
		Method:   http.MethodGet,
		Path:     "/api/v1/export",
		RawQuery: "channel_id=chan-1&format=csv",
		UserID:   "user-1",
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, csvResp.StatusCode)
	require.Contains(t, string(csvResp.Body), "hello export")

	// Missing RPC gap recorded for HasPermissionTo (fails closed).
	require.GreaterOrEqual(t, adapter.ensureAPI().MissingRPCs()["HasPermissionTo"], int64(1))

	cancel()
	require.NoError(t, <-errCh)
}
