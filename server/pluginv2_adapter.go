// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"net/http"
	"os"
	"sync"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

func isPluginV2Mode() bool {
	return os.Getenv("MM_PLUGIN_MODE") != "" ||
		os.Getenv("MM_PLUGIN_SOCKET_PATH") != "" ||
		os.Getenv("MM_PLUGIN_TLS_DIR") != ""
}

// pluginV2Adapter wires the existing channel-export Plugin to the native Plugin v2 Go SDK.
type pluginV2Adapter struct {
	sdk.BasePlugin

	plugin *Plugin

	mu  sync.Mutex
	api *gatewayAPI
}

func newPluginV2Adapter() *pluginV2Adapter {
	return &pluginV2Adapter{
		plugin: &Plugin{},
	}
}

func (a *pluginV2Adapter) ensureAPI() *gatewayAPI {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.api == nil {
		pluginID := a.PluginID()
		if pluginID == "" {
			pluginID = manifest.Id
		}
		a.api = newGatewayAPI(a.Gateway(), pluginID, a.Logger())
		a.plugin.SetAPI(a.api)
	}
	return a.api
}

func (a *pluginV2Adapter) OnConfigurationChange(_ context.Context) error {
	a.ensureAPI()
	return a.plugin.OnConfigurationChange()
}

func (a *pluginV2Adapter) OnActivate(_ context.Context) error {
	a.ensureAPI()
	return a.plugin.OnActivate()
}

func (a *pluginV2Adapter) ExecuteCommand(_ context.Context, req *sdk.ExecuteCommandRequest) (*sdk.ExecuteCommandResponse, error) {
	args := &model.CommandArgs{
		UserId:    req.UserID,
		ChannelId: req.ChannelID,
		TeamId:    req.TeamID,
		RootId:    req.RootID,
		Command:   req.Command,
		SiteURL:   req.SiteURL,
	}
	resp, appErr := a.plugin.ExecuteCommand(&plugin.Context{}, args)
	if appErr != nil {
		return nil, appErr
	}
	if resp == nil {
		return &sdk.ExecuteCommandResponse{}, nil
	}
	return &sdk.ExecuteCommandResponse{
		ResponseType: resp.ResponseType,
		Text:         resp.Text,
		Username:     resp.Username,
		IconURL:      resp.IconURL,
		Type:         resp.Type,
		Props:        resp.Props,
		GotoLocation: resp.GotoLocation,
	}, nil
}

func (a *pluginV2Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.plugin.ServeHTTP(&plugin.Context{}, w, r)
}
