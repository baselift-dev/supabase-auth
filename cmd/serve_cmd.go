package cmd

import (
	"context"
	"net"

	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/supabase/auth/internal/api"
	"github.com/supabase/auth/internal/conf"
	"github.com/supabase/auth/internal/storage"
	"github.com/supabase/auth/internal/utilities"
)

var serveCmd = cobra.Command{
	Use:  "serve",
	Long: "Start API server",
	Run: func(cmd *cobra.Command, args []string) {
		serve(cmd.Context())
	},
}

func serve(ctx context.Context) {
	config, err := conf.LoadGlobal(configFile)
	if err != nil {
		logrus.WithError(err).Fatal("unable to load config")
	}

	var authAPI *api.API
	if config.MultiProject.Enabled {
		authAPI, err = api.NewMultiProjectAPIWithVersion(config, utilities.Version)
		if err != nil {
			logrus.Fatalf("error creating multi-project runtime: %+v", err)
		}
		defer authAPI.Close()
	} else {
		db, err := storage.Dial(config)
		if err != nil {
			logrus.Fatalf("error opening database: %+v", err)
		}
		defer db.Close()
		authAPI = api.NewAPIWithVersion(config, db, utilities.Version)
	}

	addr := net.JoinHostPort(config.API.Host, config.API.Port)
	logrus.Infof("GoTrue API started on: %s", addr)

	authAPI.ListenAndServe(ctx, addr)
}
