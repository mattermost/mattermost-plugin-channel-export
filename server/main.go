// Copyright (c) 2020-present Mattermost, Inc. All Rights Reserved.
// See LICENSE.txt for license information.

package main

import (
	"github.com/mattermost/mattermost/server/public/plugin"
	"github.com/mattermost/mattermost/server/public/pluginv2"
)

func main() {
	if isPluginV2Mode() {
		pluginv2.Main(newPluginV2Adapter())
		return
	}
	plugin.ClientMain(&Plugin{})
}
