package main

import gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"

// Compile-time proof that the provider implements the SPI and exactly the
// optional interfaces Describe declares.
var (
	_ gp.Provider          = (*bbProvider)(nil)
	_ gp.ReviewLister      = (*bbProvider)(nil)
	_ gp.ThreadResolver    = (*bbProvider)(nil)
	_ gp.FileReader        = (*bbProvider)(nil)
	_ gp.CodeSearcher      = (*bbProvider)(nil)
	_ gp.ReviewerRequester = (*bbProvider)(nil)
	_ gp.Merger            = (*bbProvider)(nil)
	_ gp.WebhookManager    = (*bbProvider)(nil)
	_ gp.IdentityDeleter   = (*bbProvider)(nil)
	_ gp.BranchManager     = (*bbProvider)(nil)
)
