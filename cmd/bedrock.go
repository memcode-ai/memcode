package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/memcode-ai/memcode/internal/bedrock"
	"github.com/memcode-ai/memcode/internal/provider"
	"github.com/memcode-ai/memcode/internal/vxui"
)

// `memcode bedrock …` — the headless equivalent of /bedrock.

var bedrockConn string // --connection

var bedrockCmd = &cobra.Command{
	Use:   "bedrock",
	Short: "Connect and manage Amazon Bedrock as a credential source",
	Long: `Amazon Bedrock serves Claude, OpenAI, Amazon Nova, Llama, Mistral, DeepSeek, Qwen,
Kimi and other models from your own AWS account. memcode uses your existing AWS
credentials (aws login, IAM Identity Center/SSO, profiles, credential_process,
roles, environment keys, Bedrock API keys) and never stores AWS secrets.

Connect once with ` + "`memcode bedrock connect`" + ` (or /bedrock in the TUI), or per process:

  MEMCODE_USE_BEDROCK=1 AWS_PROFILE=my-profile AWS_REGION=us-east-1 memcode

Then choose models with /model as usual; Bedrock appears as a source
("bedrock:<name>") next to your other credentials.`,
}

var bedrockConnectCmd = &cobra.Command{
	Use:   "connect [profile]",
	Short: "Connect an AWS profile (detects profiles, auth method and region)",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		proposed, profiles := provider.BedrockDefaultConnection(ctx)
		region, _ := cmd.Flags().GetString("region")
		routing, _ := cmd.Flags().GetString("routing")
		name, _ := cmd.Flags().GetString("name")
		c := proposed
		if useKey, _ := cmd.Flags().GetBool("api-key"); useKey {
			if strings.TrimSpace(os.Getenv(bedrock.EnvBearerToken)) == "" {
				return fmt.Errorf("--api-key reads the key from %s, which is not set", bedrock.EnvBearerToken)
			}
			c.Profile, c.Auth = "", bedrock.AuthKindBearer
		} else if len(args) == 1 {
			c.Profile = args[0]
			c.Region = ""
			for _, p := range profiles {
				if p.Name == args[0] {
					c.Region = p.Region
				}
			}
		} else if c.Profile == "" && len(profiles) > 1 && interactiveTTY() {
			choices := make([]vxui.Choice, len(profiles))
			for i, p := range profiles {
				choices[i] = vxui.Choice{Label: p.Name, Desc: string(p.Method) + " " + p.Region}
			}
			i, err := vxui.Choose(ctx, "Connect Amazon Bedrock — which AWS profile?", choices, 0)
			if err != nil {
				return err
			}
			c.Profile, c.Region = profiles[i].Name, profiles[i].Region
		}
		if c.Profile == "default" {
			c.Profile = ""
		}
		if region != "" {
			c.Region = region
		}
		if c.Region == "" {
			if v := os.Getenv("AWS_REGION"); v != "" {
				c.Region = v
			} else {
				return errors.New("no region for this profile — pass --region (e.g. --region us-east-1)")
			}
		}
		if routing != "" {
			r, ok := bedrock.ParseRouting(routing)
			if !ok {
				return fmt.Errorf("--routing must be global, geo, in-region or application")
			}
			c.Routing = r
		}
		existing, _ := bedrock.LoadPersisted()
		c.Name = bedrock.DefaultName(c.ProfileLabelOrDefault(), c.Region, existing)
		if name != "" {
			c.Name = name
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		fmt.Printf("Connecting %s (profile %s, %s)…\n", c.SourceName(), c.ProfileLabel(), c.Region)
		mgr, err := provider.BedrockConnect(ctx, c, true)
		if err != nil {
			return err
		}
		fmt.Print(provider.BedrockStatus(ctx, mgr))
		fmt.Printf("\nSaved. Models from this account now appear in /model with source %s.\n", mgr.SourceName())
		return nil
	},
}

var bedrockStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Account, region, credentials, expiry and model access status",
	RunE: func(cmd *cobra.Command, args []string) error {
		return eachBedrock(cmd.Context(), func(ctx context.Context, m *bedrock.Manager) error {
			fmt.Print(provider.BedrockStatus(ctx, m))
			return nil
		})
	},
}

var bedrockModelsCmd = &cobra.Command{
	Use:   "models [filter]",
	Short: "List models with route, access state and capabilities",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		filter := ""
		if len(args) == 1 {
			filter = args[0]
		}
		rows, err := provider.BedrockModels(cmd.Context(), m, filter)
		if err != nil {
			return err
		}
		fmt.Println(provider.RenderBedrockModels(rows))
		return nil
	},
}

var bedrockRefreshCmd = &cobra.Command{
	Use:   "refresh",
	Short: "Re-run model discovery, quota and price listing (keeps the last good catalog on failure)",
	RunE: func(cmd *cobra.Command, args []string) error {
		return eachBedrock(cmd.Context(), func(ctx context.Context, m *bedrock.Manager) error {
			if _, err := m.Reopen(ctx); err != nil {
				return err
			}
			cat, err := m.Refresh(ctx)
			if err != nil {
				return fmt.Errorf("%s: discovery failed (last good catalog kept): %w", m.SourceName(), err)
			}
			perr := m.RefreshPrices(ctx, true)
			m.CheckAllAccess(ctx, false) // Refresh just re-read the quotas
			fmt.Printf("✓ %s: %d models\n", m.SourceName(), len(cat.Models))
			for _, w := range cat.Warnings {
				fmt.Printf("  ⚠ %s\n", w)
			}
			if perr != nil {
				fmt.Printf("  ⚠ pricing refresh failed (previous prices kept): %v\n", perr)
			}
			return nil
		})
	},
}

var bedrockTestCmd = &cobra.Command{
	Use:   "test <model>",
	Short: "Run ONE small inference to verify access and tool use (≤256 output tokens)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Minute)
		defer cancel()
		if _, err := m.EnsureCatalog(ctx); err != nil {
			return err
		}
		p := provider.BedrockTest(ctx, m, args[0])
		fmt.Println(p.String())
		if !p.OK {
			return errors.New("test failed")
		}
		return nil
	},
}

var bedrockRoutingCmd = &cobra.Command{
	Use:   "routing <global|geo|in-region|application>",
	Short: "Set the saved connection's inference routing",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		r, ok := bedrock.ParseRouting(args[0])
		if !ok {
			return fmt.Errorf("routing must be global, geo, in-region or application")
		}
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		if err := provider.BedrockSetRouting(m.Conn().Name, r); err != nil {
			return err
		}
		fmt.Printf("%s routing → %s\n", m.SourceName(), r)
		return nil
	},
}

var bedrockPinCmd = &cobra.Command{
	Use:   "pin <model> [invocation-id|--clear]",
	Short: "Bind a model to one exact Bedrock target (profile ID/ARN or model ID)",
	Long: "Pins a model to one discovered invocation target on the saved connection, overriding routing for\n" +
		"that model only. With only <model>, lists the discovered targets. --clear removes the pin.",
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		if _, err := m.EnsureCatalog(ctx); err != nil && m.Catalog() == nil {
			return err
		}
		clear, _ := cmd.Flags().GetBool("clear")
		target := ""
		if len(args) == 2 {
			target = args[1]
		} else if !clear {
			target = "?" // never a real target: lists the choices
		}
		msg, err := provider.BedrockPin(m, args[0], target)
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	},
}

var bedrockLimitCmd = &cobra.Command{
	Use:   "limit <model> <window=N|output=N|clear>...",
	Short: "Override a model's context window / max output on the saved connection",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
		defer cancel()
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		if _, err := m.EnsureCatalog(ctx); err != nil && m.Catalog() == nil {
			return err
		}
		msg, err := provider.BedrockSetLimit(m, args[0], args[1:])
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	},
}

var bedrockDisconnectCmd = &cobra.Command{
	Use:   "disconnect [name]",
	Short: "Forget a saved Bedrock connection (AWS configuration untouched)",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := bedrockConn
		if len(args) == 1 {
			name = args[0]
		}
		m, err := provider.PickBedrock(name)
		if err != nil {
			return err
		}
		msg, err := provider.BedrockDisconnect(m.Conn().Name)
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	},
}

func eachBedrock(ctx context.Context, fn func(context.Context, *bedrock.Manager) error) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if bedrockConn != "" {
		m, err := provider.PickBedrock(bedrockConn)
		if err != nil {
			return err
		}
		return fn(ctx, m)
	}
	mgrs := provider.BedrockManagers()
	if len(mgrs) == 0 {
		return fmt.Errorf("no Bedrock connection — run `memcode bedrock connect`, or set %s=1 with AWS_PROFILE and AWS_REGION", bedrock.EnvUseBedrock)
	}
	var errs []string
	for _, m := range mgrs {
		if err := fn(ctx, m); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func init() {
	bedrockCmd.PersistentFlags().StringVar(&bedrockConn, "connection", "", "Bedrock connection name (default: the only one)")
	bedrockConnectCmd.Flags().Bool("api-key", false, "authenticate with the Bedrock API key in AWS_BEARER_TOKEN_BEDROCK (never used implicitly)")
	bedrockConnectCmd.Flags().String("region", "", "AWS region (default: the profile's region, else AWS_REGION)")
	bedrockConnectCmd.Flags().String("routing", "", "global (default), geo, in-region or application")
	bedrockPinCmd.Flags().Bool("clear", false, "remove the model's pin")
	bedrockConnectCmd.Flags().String("name", "", "connection name (default: the profile name)")
	bedrockCmd.AddCommand(bedrockConnectCmd, bedrockStatusCmd, bedrockModelsCmd, bedrockRefreshCmd, bedrockTestCmd, bedrockRoutingCmd, bedrockPinCmd, bedrockLimitCmd, bedrockDisconnectCmd)
	rootCmd.AddCommand(bedrockCmd)
}
