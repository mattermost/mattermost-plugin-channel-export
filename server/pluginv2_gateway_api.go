// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/mattermost/mattermost/server/platform/services/pluginv2/sdk"
	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
)

const gatewayRPCTimeout = 10 * time.Second

// ErrMissingV2RPC is returned when a v1 plugin.API method has no CoreGatewayService v2 RPC.
var ErrMissingV2RPC = errors.New("pluginv2: missing CoreGatewayService v2 RPC")

// gatewayAPI adapts *sdk.GatewayClient to Mattermost's plugin.API interface so
// existing channel-export business logic runs unmodified on Plugin v2.
type gatewayAPI struct {
	plugin.API

	client   *sdk.GatewayClient
	pluginID string
	logger   *slog.Logger

	mu          sync.Mutex
	missingRPCs map[string]int64
}

func newGatewayAPI(client *sdk.GatewayClient, pluginID string, logger *slog.Logger) *gatewayAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &gatewayAPI{
		client:      client,
		pluginID:    pluginID,
		logger:      logger,
		missingRPCs: make(map[string]int64),
	}
}

func (g *gatewayAPI) recordMissing(method string) {
	g.mu.Lock()
	g.missingRPCs[method]++
	g.mu.Unlock()
}

// MissingRPCs returns a snapshot of v1 plugin.API calls that lack a Gateway v2 RPC.
func (g *gatewayAPI) MissingRPCs() map[string]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int64, len(g.missingRPCs))
	for k, v := range g.missingRPCs {
		out[k] = v
	}
	return out
}

func (g *gatewayAPI) rpcCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), gatewayRPCTimeout)
}

func appErr(where string, err error) *model.AppError {
	if err == nil {
		return nil
	}
	return model.NewAppError(where, "pluginv2.gateway.error", nil, err.Error(), http.StatusInternalServerError)
}

// --- Configuration & System ---

func (g *gatewayAPI) LoadPluginConfiguration(dest any) error {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	cfgMap, err := g.client.GetOwnPluginConfig(ctx, g.pluginID)
	if err != nil {
		return err
	}
	if len(cfgMap) == 0 {
		return nil
	}
	raw, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dest)
}

func (g *gatewayAPI) GetConfig() *model.Config {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	sc, err := g.client.GetConfig(ctx)
	if err != nil || sc == nil {
		cfg := &model.Config{}
		cfg.SetDefaults()
		return cfg
	}
	cfg := &model.Config{}
	cfg.SetDefaults()
	cfg.ServiceSettings.SiteURL = model.NewPointer(sc.SiteURL)
	if sc.MaxFileSize > 0 {
		cfg.FileSettings.MaxFileSize = model.NewPointer(sc.MaxFileSize)
	}
	cfg.FileSettings.EnableFileAttachments = model.NewPointer(sc.EnableFileAttachments)
	// Note: sdk.SiteConfig does not expose PrivacySettings.ShowEmailAddress or
	// TeamSettings.ExperimentalViewArchivedChannels; both default to false (fail-closed).
	cfg.PrivacySettings.ShowEmailAddress = model.NewPointer(false)
	cfg.TeamSettings.ExperimentalViewArchivedChannels = model.NewPointer(false)
	return cfg
}

func (g *gatewayAPI) GetLicense() *model.License {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	lic, err := g.client.GetLicense(ctx)
	if err != nil || lic == nil || !lic.Licensed {
		return nil
	}
	out := &model.License{
		Id:           lic.ID,
		SkuShortName: lic.SkuShortName,
		Features:     &model.Features{},
	}
	if len(lic.FeaturesJSON) > 0 {
		_ = json.Unmarshal(lic.FeaturesJSON, out.Features)
	}
	return out
}

func (g *gatewayAPI) GetServerVersion() string {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	ver, err := g.client.GetServerVersion(ctx)
	if err != nil {
		return ""
	}
	return ver
}

// --- Bots & Commands ---

func (g *gatewayAPI) EnsureBotUser(bot *model.Bot) (string, error) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	return g.client.EnsureBotUser(ctx, &sdk.EnsureBotUserRequest{
		Username:    bot.Username,
		DisplayName: bot.DisplayName,
		Description: bot.Description,
	})
}

func (g *gatewayAPI) RegisterCommand(command *model.Command) error {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	var acJSON json.RawMessage
	if command.AutocompleteData != nil {
		if b, err := json.Marshal(command.AutocompleteData); err == nil {
			acJSON = b
		}
	}
	return g.client.RegisterCommand(ctx, &sdk.CommandRegistration{
		TeamID:               command.TeamId,
		Trigger:              command.Trigger,
		DisplayName:          command.DisplayName,
		Description:          command.Description,
		AutoComplete:         command.AutoComplete,
		AutoCompleteDesc:     command.AutoCompleteDesc,
		AutoCompleteHint:     command.AutoCompleteHint,
		AutocompleteDataJSON: acJSON,
		AutocompleteIconData: command.AutocompleteIconData,
		IconURL:              command.IconURL,
		Username:             command.Username,
	})
}

// --- Channels, Teams, Users, Permissions ---

func (g *gatewayAPI) GetChannel(channelID string) (*model.Channel, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	ch, err := g.client.GetChannel(ctx, "", channelID)
	if err != nil {
		return nil, appErr("gatewayAPI.GetChannel", err)
	}
	return &model.Channel{
		Id:          ch.ID,
		TeamId:      ch.TeamID,
		Type:        model.ChannelType(ch.Type),
		Name:        ch.Name,
		DisplayName: ch.DisplayName,
		Header:      ch.Header,
		Purpose:     ch.Purpose,
		DeleteAt:    ch.DeleteAt,
	}, nil
}

func (g *gatewayAPI) GetDirectChannel(userID1, userID2 string) (*model.Channel, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	ch, err := g.client.GetDirectChannel(ctx, "", userID1, userID2)
	if err != nil {
		return nil, appErr("gatewayAPI.GetDirectChannel", err)
	}
	return &model.Channel{
		Id:          ch.ID,
		TeamId:      ch.TeamID,
		Type:        model.ChannelType(ch.Type),
		Name:        ch.Name,
		DisplayName: ch.DisplayName,
		DeleteAt:    ch.DeleteAt,
	}, nil
}

func (g *gatewayAPI) GetTeam(teamID string) (*model.Team, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	tm, err := g.client.GetTeam(ctx, "", teamID)
	if err != nil {
		return nil, appErr("gatewayAPI.GetTeam", err)
	}
	return &model.Team{
		Id:          tm.ID,
		Name:        tm.Name,
		DisplayName: tm.DisplayName,
		Type:        tm.Type,
		DeleteAt:    tm.DeleteAt,
	}, nil
}

func (g *gatewayAPI) GetUser(userID string) (*model.User, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	u, err := g.client.GetUser(ctx, "", userID)
	if err != nil {
		return nil, appErr("gatewayAPI.GetUser", err)
	}
	return &model.User{
		Id:        u.ID,
		Username:  u.Username,
		Email:     u.Email,
		FirstName: u.FirstName,
		LastName:  u.LastName,
		Nickname:  u.Nickname,
		Roles:     u.Roles,
		IsBot:     u.IsBot,
		DeleteAt:  u.DeleteAt,
		Props:     u.Props,
		Locale:    u.Locale,
	}, nil
}

func (g *gatewayAPI) HasPermissionTo(userID string, permission *model.Permission) bool {
	// GAP: CoreGatewayService v2 exposes HasPermissionToChannel and HasPermissionToTeam,
	// but not system-level HasPermissionTo. Fail closed and record the gap.
	g.recordMissing("HasPermissionTo")
	return false
}

func (g *gatewayAPI) HasPermissionToChannel(userID, channelID string, permission *model.Permission) bool {
	if permission == nil {
		return false
	}
	ctx, cancel := g.rpcCtx()
	defer cancel()

	allowed, err := g.client.HasPermissionToChannel(ctx, "", userID, channelID, permission.Id)
	if err != nil {
		return false
	}
	return allowed
}

// --- Posts & Files ---

func (g *gatewayAPI) GetPostsForChannel(channelID string, page, perPage int) (*model.PostList, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	posts, err := g.client.GetPostsForChannel(ctx, "", channelID, page, perPage)
	if err != nil {
		return nil, appErr("gatewayAPI.GetPostsForChannel", err)
	}
	pl := model.NewPostList()
	for _, p := range posts {
		mp := sdkPostToModel(p)
		pl.AddPost(mp)
		pl.AddOrder(mp.Id)
	}
	return pl, nil
}

func (g *gatewayAPI) CreatePost(post *model.Post) (*model.Post, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	var propsJSON json.RawMessage
	if len(post.Props) > 0 {
		if b, err := json.Marshal(post.Props); err == nil {
			propsJSON = b
		}
	}
	created, err := g.client.CreatePost(ctx, "", &sdk.CreatePostRequest{
		ChannelID: post.ChannelId,
		UserID:    post.UserId,
		Message:   post.Message,
		Type:      post.Type,
		RootID:    post.RootId,
		FileIDs:   post.FileIds,
		PropsJSON: propsJSON,
		CreateAt:  post.CreateAt,
	})
	if err != nil {
		return nil, appErr("gatewayAPI.CreatePost", err)
	}
	return sdkPostToModel(created), nil
}

func (g *gatewayAPI) UploadFile(data []byte, channelID, filename string) (*model.FileInfo, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	fi, err := g.client.UploadFile(ctx, "", channelID, filename, data)
	if err != nil {
		return nil, appErr("gatewayAPI.UploadFile", err)
	}
	return &model.FileInfo{
		Id:        fi.ID,
		CreatorId: fi.UserID,
		PostId:    fi.PostID,
		ChannelId: fi.ChannelID,
		Name:      fi.Name,
		Extension: fi.Extension,
		Size:      fi.Size,
		MimeType:  fi.MimeType,
		CreateAt:  fi.CreateAt,
	}, nil
}

// --- KV Store (used by pluginapi/cluster.Mutex) ---

func (g *gatewayAPI) KVGet(key string) ([]byte, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	val, found, err := g.client.KVGet(ctx, key)
	if err != nil {
		return nil, appErr("gatewayAPI.KVGet", err)
	}
	if !found {
		return nil, nil
	}
	return val, nil
}

func (g *gatewayAPI) KVSet(key string, value []byte) *model.AppError {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	return appErr("gatewayAPI.KVSet", g.client.KVSet(ctx, key, value, 0))
}

func (g *gatewayAPI) KVDelete(key string) *model.AppError {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	return appErr("gatewayAPI.KVDelete", g.client.KVDelete(ctx, key))
}

func (g *gatewayAPI) KVSetWithOptions(key string, value []byte, options model.PluginKVSetOptions) (bool, *model.AppError) {
	ctx, cancel := g.rpcCtx()
	defer cancel()

	if options.Atomic {
		ok, err := g.client.KVCompareAndSet(ctx, &sdk.KVCompareAndSetRequest{
			Key:           key,
			HasOldValue:   options.OldValue != nil,
			OldValue:      options.OldValue,
			DeleteOnMatch: value == nil,
			NewValue:      value,
			TTLSeconds:    options.ExpireInSeconds,
		})
		if err != nil {
			return false, appErr("gatewayAPI.KVSetWithOptions", err)
		}
		return ok, nil
	}

	if value == nil {
		if err := g.client.KVDelete(ctx, key); err != nil {
			return false, appErr("gatewayAPI.KVSetWithOptions", err)
		}
		return true, nil
	}
	if err := g.client.KVSet(ctx, key, value, options.ExpireInSeconds); err != nil {
		return false, appErr("gatewayAPI.KVSetWithOptions", err)
	}
	return true, nil
}

// --- Local Logging ---

func (g *gatewayAPI) LogDebug(msg string, keyValuePairs ...any) { g.logger.Debug(msg, keyValuePairs...) }
func (g *gatewayAPI) LogInfo(msg string, keyValuePairs ...any)  { g.logger.Info(msg, keyValuePairs...) }
func (g *gatewayAPI) LogWarn(msg string, keyValuePairs ...any)  { g.logger.Warn(msg, keyValuePairs...) }
func (g *gatewayAPI) LogError(msg string, keyValuePairs ...any) { g.logger.Error(msg, keyValuePairs...) }

func sdkPostToModel(p *sdk.Post) *model.Post {
	if p == nil {
		return nil
	}
	mp := &model.Post{
		Id:        p.ID,
		ChannelId: p.ChannelID,
		UserId:    p.UserID,
		Message:   p.Message,
		Type:      p.Type,
		RootId:    p.RootID,
		FileIds:   p.FileIDs,
		CreateAt:  p.CreateAt,
		UpdateAt:  p.UpdateAt,
		DeleteAt:  p.DeleteAt,
	}
	if len(p.PropsJSON) > 0 {
		var props model.StringInterface
		if err := json.Unmarshal(p.PropsJSON, &props); err == nil {
			mp.Props = props
		}
	} else if len(p.Props) > 0 {
		mp.Props = make(model.StringInterface, len(p.Props))
		for k, v := range p.Props {
			mp.Props[k] = v
		}
	}
	return mp
}
