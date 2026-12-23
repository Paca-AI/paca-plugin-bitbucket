// Package main implements the com.paca.bitbucket backend WASM plugin: the
// Bitbucket Cloud provider of Paca's Git provider SPI (gitprovider.v1). Core
// drives it through the internal-only POST /_git/:op routes; the plugin has no
// routes of its own and no frontend. Connections are Atlassian API tokens or
// Bitbucket access tokens, kept encrypted here.
package main

import (
	plugin "github.com/Paca-AI/plugin-sdk-go"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/serve"
)

// bitbucketPlugin implements plugin.Plugin.
type bitbucketPlugin struct {
	db  *plugin.DB
	log *plugin.Logger
	cfg *plugin.Config
}

// Init mounts the provider operations.
func (p *bitbucketPlugin) Init(ctx *plugin.Context) error {
	p.db = ctx.DB()
	p.log = ctx.Log()
	p.cfg = ctx.Config()
	prov := newBBProvider(newDBStore(p))
	prov.warn = p.log.Warn
	serve.Register(ctx, prov)
	return nil
}

// Shutdown is a no-op for this plugin.
func (p *bitbucketPlugin) Shutdown() {}
