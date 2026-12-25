// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/mattermost/mattermost/server/public/model"
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginv2"
	"github.com/mattermost/mattermost/server/public/pluginv2/compat"
)

func isPluginV2Mode() bool {
	return os.Getenv("MM_PLUGIN_MODE") != "" ||
		os.Getenv("MM_PLUGIN_SOCKET_PATH") != "" ||
		os.Getenv("MM_PLUGIN_TLS_DIR") != ""
}

// pluginV2Adapter wires the existing channel-export Plugin to the native Plugin v2 Go SDK.
type pluginV2Adapter struct {
	pluginv2.BasePlugin

	plugin *Plugin

	mu  sync.Mutex
	api *compatPluginAPI
}

func newPluginV2Adapter() *pluginV2Adapter {
	return &pluginV2Adapter{plugin: &Plugin{}}
}

func (a *pluginV2Adapter) ensureAPI() *compatPluginAPI {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.api == nil {
		pluginID := a.PluginID()
		if pluginID == "" {
			pluginID = manifest.Id
		}
		logger := a.Logger()
		if logger == nil {
			logger = slog.Default()
		}
		a.api = &compatPluginAPI{
			c:        compat.New(a.Gateway()),
			pluginID: pluginID,
			logger:   logger,
		}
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

// OnShutdown performs local graceful teardown without invoking OnDeactivate.
func (a *pluginV2Adapter) OnShutdown(_ context.Context) error {
	return nil
}

func (a *pluginV2Adapter) ExecuteCommand(_ context.Context, req *pluginv2.ExecuteCommandRequest) (*pluginv2.ExecuteCommandResponse, error) {
	args := &model.CommandArgs{
		UserId:    req.UserID,
		ChannelId: req.ChannelID,
		TeamId:    req.TeamID,
		RootId:    req.RootID,
		Command:   req.Command,
		SiteURL:   req.SiteURL,
		TriggerId: req.TriggerID,
	}
	resp, appErr := a.plugin.ExecuteCommand(&plugin.Context{}, args)
	if appErr != nil {
		return nil, appErr
	}
	if resp == nil {
		return &pluginv2.ExecuteCommandResponse{}, nil
	}
	return &pluginv2.ExecuteCommandResponse{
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

// compatPluginAPI bridges plugin.API calls to the SDK's compat.API.
type compatPluginAPI struct {
	plugin.API

	c        *compat.API
	pluginID string
	logger   *slog.Logger
}

func (g *compatPluginAPI) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), compat.DefaultTimeout)
}

func v2AppErr(where string, err error) *model.AppError {
	if err == nil {
		return nil
	}
	return model.NewAppError(where, "pluginv2.gateway.error", nil, err.Error(), http.StatusInternalServerError)
}

func (g *compatPluginAPI) LoadPluginConfiguration(dest any) error {
	ctx, cancel := g.ctx()
	defer cancel()
	cfgMap, err := g.c.Gateway().GetOwnPluginConfig(ctx, g.pluginID)
	if err != nil || len(cfgMap) == 0 {
		return err
	}
	raw, err := json.Marshal(cfgMap)
	if err != nil {
		return err
	}
	// A v1 plugin also starts with the other settings when one has the wrong type.
	err = json.Unmarshal(raw, dest)
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		g.logger.Error("A setting has the wrong type and is ignored", "setting", typeErr.Field, "error", typeErr.Error())
		return nil
	}
	return err
}

func (g *compatPluginAPI) GetConfig() *model.Config {
	cfg := &model.Config{}
	cfg.SetDefaults()
	sc, err := g.c.GetConfig()
	if err != nil || sc == nil {
		return cfg
	}
	cfg.ServiceSettings.SiteURL = model.NewPointer(sc.SiteURL)
	if sc.MaxFileSize > 0 {
		cfg.FileSettings.MaxFileSize = model.NewPointer(sc.MaxFileSize)
	}
	cfg.FileSettings.EnableFileAttachments = model.NewPointer(sc.EnableFileAttachments)
	cfg.PrivacySettings.ShowEmailAddress = model.NewPointer(sc.ShowEmailAddress)
	return cfg
}

func (g *compatPluginAPI) GetLicense() *model.License {
	ctx, cancel := g.ctx()
	defer cancel()
	lic, err := g.c.Gateway().GetLicense(ctx)
	if err != nil || lic == nil || !lic.Licensed {
		return nil
	}
	out := &model.License{Id: lic.ID, SkuShortName: lic.SkuShortName, Features: &model.Features{}}
	if len(lic.FeaturesJSON) > 0 {
		_ = json.Unmarshal(lic.FeaturesJSON, out.Features)
	}
	return out
}

func (g *compatPluginAPI) GetServerVersion() string {
	ver, _ := g.c.GetServerVersion()
	return ver
}

func (g *compatPluginAPI) EnsureBotUser(bot *model.Bot) (string, error) {
	ctx, cancel := g.ctx()
	defer cancel()
	return g.c.Gateway().EnsureBotUser(ctx, &pluginv2.EnsureBotUserRequest{
		Username:    bot.Username,
		DisplayName: bot.DisplayName,
		Description: bot.Description,
	})
}

func (g *compatPluginAPI) RegisterCommand(command *model.Command) error {
	ctx, cancel := g.ctx()
	defer cancel()
	var acJSON json.RawMessage
	if command.AutocompleteData != nil {
		acJSON, _ = json.Marshal(command.AutocompleteData)
	}
	return g.c.Gateway().RegisterCommand(ctx, &pluginv2.CommandRegistration{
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

func (g *compatPluginAPI) GetChannel(channelID string) (*model.Channel, *model.AppError) {
	ch, err := g.c.GetChannel(channelID)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.GetChannel", err)
	}
	return v2ChannelToModel(ch), nil
}

func (g *compatPluginAPI) GetDirectChannel(userID1, userID2 string) (*model.Channel, *model.AppError) {
	ctx, cancel := g.ctx()
	defer cancel()
	ch, err := g.c.Gateway().GetDirectChannel(ctx, "", userID1, userID2)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.GetDirectChannel", err)
	}
	return v2ChannelToModel(ch), nil
}

func (g *compatPluginAPI) GetTeam(teamID string) (*model.Team, *model.AppError) {
	ctx, cancel := g.ctx()
	defer cancel()
	tm, err := g.c.Gateway().GetTeam(ctx, "", teamID)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.GetTeam", err)
	}
	return &model.Team{Id: tm.ID, Name: tm.Name, DisplayName: tm.DisplayName, Type: tm.Type, DeleteAt: tm.DeleteAt}, nil
}

func (g *compatPluginAPI) GetUser(userID string) (*model.User, *model.AppError) {
	u, err := g.c.GetUser(userID)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.GetUser", err)
	}
	return &model.User{
		Id: u.ID, Username: u.Username, Email: u.Email,
		FirstName: u.FirstName, LastName: u.LastName, Nickname: u.Nickname,
		Roles: u.Roles, IsBot: u.IsBot, DeleteAt: u.DeleteAt, Props: u.Props, Locale: u.Locale,
	}, nil
}

func (g *compatPluginAPI) HasPermissionTo(userID string, permission *model.Permission) bool {
	if permission == nil {
		return false
	}
	allowed, err := g.c.HasPermissionTo(userID, permission.Id)
	return err == nil && allowed
}

func (g *compatPluginAPI) HasPermissionToChannel(userID, channelID string, permission *model.Permission) bool {
	if permission == nil {
		return false
	}
	ctx, cancel := g.ctx()
	defer cancel()
	allowed, err := g.c.Gateway().HasPermissionToChannel(ctx, "", userID, channelID, permission.Id)
	return err == nil && allowed
}

func (g *compatPluginAPI) GetPostsForChannel(channelID string, page, perPage int) (*model.PostList, *model.AppError) {
	ctx, cancel := g.ctx()
	defer cancel()
	posts, err := g.c.Gateway().GetPostsForChannel(ctx, "", channelID, page, perPage)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.GetPostsForChannel", err)
	}
	pl := model.NewPostList()
	for _, p := range posts {
		mp := v2PostToModel(p)
		pl.AddPost(mp)
		pl.AddOrder(mp.Id)
	}
	return pl, nil
}

func (g *compatPluginAPI) CreatePost(post *model.Post) (*model.Post, *model.AppError) {
	var propsJSON json.RawMessage
	if len(post.Props) > 0 {
		propsJSON, _ = json.Marshal(post.Props)
	}
	created, err := g.c.CreatePost(&pluginv2.CreatePostRequest{
		ChannelID: post.ChannelId, UserID: post.UserId, Message: post.Message,
		Type: post.Type, RootID: post.RootId, FileIDs: post.FileIds, PropsJSON: propsJSON, CreateAt: post.CreateAt,
	})
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.CreatePost", err)
	}
	return v2PostToModel(created), nil
}

func (g *compatPluginAPI) UploadFile(data []byte, channelID, filename string) (*model.FileInfo, *model.AppError) {
	ctx, cancel := g.ctx()
	defer cancel()
	fi, err := g.c.Gateway().UploadFile(ctx, "", channelID, filename, data)
	if err != nil {
		return nil, v2AppErr("compatPluginAPI.UploadFile", err)
	}
	return &model.FileInfo{
		Id: fi.ID, CreatorId: fi.UserID, PostId: fi.PostID, ChannelId: fi.ChannelID,
		Name: fi.Name, Extension: fi.Extension, Size: fi.Size, MimeType: fi.MimeType, CreateAt: fi.CreateAt,
	}, nil
}

func (g *compatPluginAPI) KVGet(key string) ([]byte, *model.AppError) {
	val, err := g.c.KVGet(key)
	return val, v2AppErr("compatPluginAPI.KVGet", err)
}

func (g *compatPluginAPI) KVSet(key string, value []byte) *model.AppError {
	return v2AppErr("compatPluginAPI.KVSet", g.c.KVSet(key, value))
}

func (g *compatPluginAPI) KVDelete(key string) *model.AppError {
	ctx, cancel := g.ctx()
	defer cancel()
	return v2AppErr("compatPluginAPI.KVDelete", g.c.Gateway().KVDelete(ctx, key))
}

func (g *compatPluginAPI) KVSetWithOptions(key string, value []byte, options model.PluginKVSetOptions) (bool, *model.AppError) {
	ctx, cancel := g.ctx()
	defer cancel()
	if options.Atomic {
		ok, err := g.c.Gateway().KVCompareAndSet(ctx, &pluginv2.KVCompareAndSetRequest{
			Key: key, HasOldValue: options.OldValue != nil, OldValue: options.OldValue,
			DeleteOnMatch: value == nil, NewValue: value, TTLSeconds: options.ExpireInSeconds,
		})
		return ok, v2AppErr("compatPluginAPI.KVSetWithOptions", err)
	}
	if value == nil {
		err := g.c.Gateway().KVDelete(ctx, key)
		return err == nil, v2AppErr("compatPluginAPI.KVSetWithOptions", err)
	}
	err := g.c.Gateway().KVSet(ctx, key, value, options.ExpireInSeconds)
	return err == nil, v2AppErr("compatPluginAPI.KVSetWithOptions", err)
}

func (g *compatPluginAPI) LogDebug(msg string, kv ...any) { g.logger.Debug(msg, kv...) }
func (g *compatPluginAPI) LogInfo(msg string, kv ...any)  { g.logger.Info(msg, kv...) }
func (g *compatPluginAPI) LogWarn(msg string, kv ...any)  { g.logger.Warn(msg, kv...) }
func (g *compatPluginAPI) LogError(msg string, kv ...any) { g.logger.Error(msg, kv...) }

func v2ChannelToModel(ch *pluginv2.Channel) *model.Channel {
	return &model.Channel{
		Id: ch.ID, TeamId: ch.TeamID, Type: model.ChannelType(ch.Type),
		Name: ch.Name, DisplayName: ch.DisplayName, Header: ch.Header, Purpose: ch.Purpose, DeleteAt: ch.DeleteAt,
	}
}

func v2PostToModel(p *pluginv2.Post) *model.Post {
	if p == nil {
		return nil
	}
	mp := &model.Post{
		Id: p.ID, ChannelId: p.ChannelID, UserId: p.UserID, Message: p.Message,
		Type: p.Type, RootId: p.RootID, FileIds: p.FileIDs,
		CreateAt: p.CreateAt, UpdateAt: p.UpdateAt, DeleteAt: p.DeleteAt,
	}
	if len(p.PropsJSON) > 0 {
		var props model.StringInterface
		if json.Unmarshal(p.PropsJSON, &props) == nil {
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
