package cmd

import (
	"github.com/spf13/cobra"

	"github.com/helmfile/helmfile/pkg/app"
	"github.com/helmfile/helmfile/pkg/config"
)

// NewDestroyCmd returns destroy subcmd
func NewDestroyCmd(globalCfg *config.GlobalImpl) *cobra.Command {
	destroyOptions := config.NewDestroyOptions()

	cmd := &cobra.Command{
		Use:   "destroy",
		Short: "Destroys and then purges releases",
		RunE: func(cmd *cobra.Command, args []string) error {
			destroyImpl := config.NewDestroyImpl(globalCfg, destroyOptions)
			err := config.NewCLIConfigImpl(destroyImpl.GlobalImpl)
			if err != nil {
				return err
			}

			if err := destroyImpl.ValidateConfig(); err != nil {
				return err
			}

			a := app.New(destroyImpl)
			return toCLIError(destroyImpl.GlobalImpl, a.Destroy(destroyImpl))
		},
	}

	f := cmd.Flags()
	f.StringVar(&globalCfg.GlobalOptions.Args, "args", "", "pass args to helm exec")
	f.StringVar(&destroyOptions.Cascade, "cascade", "", "pass cascade to helm exec, default: background")
	f.IntVar(&destroyOptions.Concurrency, "concurrency", 0, "maximum number of concurrent helm processes to run, 0 is unlimited")
	f.BoolVar(&destroyOptions.SkipCharts, "skip-charts", false, "don't prepare charts when destroying releases")
	deleteWaitHelp := `set "helm uninstall --wait" for every release, overriding ` +
		`helmDefaults.deleteWait and releases[].deleteWait`
	deleteTimeoutHelp := "time in seconds to wait for helm uninstall --wait, overriding " +
		"helmDefaults.deleteTimeout and releases[].deleteTimeout. 0 keeps the helmfile setting, or helm's default of 300"
	f.BoolVar(&destroyOptions.DeleteWait, "deleteWait", false, deleteWaitHelp)
	f.IntVar(&destroyOptions.DeleteTimeout, "deleteTimeout", 0, deleteTimeoutHelp)

	return cmd
}
