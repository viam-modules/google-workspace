// Package main is the Viam module entrypoint for viam:google-workspace.
package main

import (
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/module"
	"go.viam.com/rdk/resource"

	"github.com/viam-modules/google-workspace/gmailsyncer"
	"github.com/viam-modules/google-workspace/mailtools"
	"github.com/viam-modules/google-workspace/photosyncer"
	"github.com/viam-modules/google-workspace/webapp"
)

func main() {
	module.ModularMain(
		resource.APIModel{API: generic.API, Model: gmailsyncer.Model},
		resource.APIModel{API: generic.API, Model: photosyncer.Model},
		resource.APIModel{API: generic.API, Model: mailtools.Model},
		resource.APIModel{API: generic.API, Model: webapp.Model},
	)
}
