package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mitchellh/mapstructure"
	"github.com/spf13/cobra"

	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func newPrepareV5Cmd(deps Dependencies) *cobra.Command {
	var dir, seed string
	cmd := &cobra.Command{Use: "prepare-v5", Short: "Prepare private V5 deployment files using the existing platform store", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()
			cmd.SetContext(ctx)
			if !filepath.IsAbs(dir) {
				return errors.New("--output-dir must be an absolute private directory")
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			cfg, err := deps.LoadConfig(loadOptionsFromFlags(cmd, false))
			if err != nil {
				return err
			}
			cipher, err := cluster.NewCipherFromEnv()
			if err != nil {
				return errors.New("existing AEGISOPS_ENC_KEY is required")
			}
			st, _, err := openPlatformStoreContext(cmd.Context(), cfg)
			if err != nil {
				return errors.New("cannot connect to the configured platform database")
			}
			defer st.Close()
			if err := store.IsReady(cmd.Context(), st); err != nil {
				return errors.New("run db migrate before prepare-v5")
			}
			// Read the same effective catalog as the API; never invent profile IDs.
			settingsService := settings.New(st, settings.WithCipher(cipher))
			if err := settingsService.MigrateModels(cmd.Context(), cfg); err != nil {
				return fmt.Errorf("migrate model catalog: %w", err)
			}
			runtime, err := settingsService.LoadRuntimeConfig(cmd.Context(), cfg)
			if err != nil {
				return fmt.Errorf("load Runtime model catalog: %w", err)
			}
			// Preserve the effective transport and Agent policy, not only profiles.
			// Never export platform/cluster credentials into the Runtime Secret.
			var runtimeValues map[string]any
			if err := mapstructure.Decode(struct {
				LLM   config.LLMConfig   `mapstructure:"llm"`
				Agent config.AgentConfig `mapstructure:"agent"`
			}{runtime.LLM, runtime.Agent}, &runtimeValues); err != nil {
				return errors.New("encode effective Runtime configuration")
			}
			model, err := json.Marshal(runtimeValues)
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "config.yaml"), model, 0o600); err != nil {
				return err
			}
			registry, ok := st.(store.WorkloadIdentityStore)
			if !ok {
				return errors.New("workload identity store unavailable")
			}
			prepare, ok := st.(interface {
				PrepareWorkloadEnrollment(context.Context, store.WorkloadEnrollment) error
			})
			if !ok {
				return errors.New("workload installation store unavailable")
			}
			authority := controlapi.AuthorityProvider{Settings: st.Settings(), Registry: registry, Cipher: cipher, TrustDomain: "aegisops.internal"}
			if err := authority.Initialize(cmd.Context()); err != nil {
				return err
			}
			bundle, err := authority.TrustBundle(cmd.Context())
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "ca.crt"), bundle, 0o600); err != nil {
				return err
			}
			for _, item := range []struct{ id, file, audience, role, instance string }{
				{"runtime-api", "runtime-token", "api", "runtime", "runtime1"},
				{"executor-api", "executor-api-token", "api", "tool-executor", "worker1"},
				{"executor-gateway", "executor-gateway-token", "gateway", "tool-executor", "worker1"},
				{"gateway-api", "gateway-token", "api", "gateway", "gateway1"},
			} {
				tokenPath := filepath.Join(dir, item.file)
				if seed != "" {
					tokenPath = filepath.Join(seed, item.file)
				}
				token, err := privateBootstrapToken(tokenPath)
				if err != nil {
					return err
				}
				digest := sha256.Sum256(token)
				err = prepare.PrepareWorkloadEnrollment(cmd.Context(), store.WorkloadEnrollment{ID: item.id,
					Principal:     "spiffe://aegisops.internal/" + item.audience + "/" + item.role + "/" + item.instance,
					BootstrapHash: hex.EncodeToString(digest[:]), BootstrapExpiresAt: time.Now().UTC().Add(10 * time.Minute)})
				if err != nil {
					return fmt.Errorf("prepare %s (existing identity preserved): %w", item.id, err)
				}
			}
			if cfg.Platform.Store.IsMySQL() {
				if err := prepareGatewayReader(cmd.Context(), cfg.Platform.Store.DSN, filepath.Join(dir, "gateway-dsn"), seed); err != nil {
					return err
				}
			}
			fmt.Fprintln(cmd.OutOrStdout(), "V5 deployment files prepared; no credentials printed")
			return nil
		}}
	cmd.Flags().StringVar(&dir, "output-dir", "", "Private deployment state directory (required; reuse on retry)")
	cmd.Flags().StringVar(&seed, "seed-dir", "", "Read installation tokens from a mounted deployment Secret")
	return cmd
}

func privateBootstrapToken(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if len(data) < 26 {
			return nil, errors.New("invalid existing bootstrap token")
		}
		return data, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	data = []byte(rand.Text())
	return data, os.WriteFile(path, data, 0o600)
}

func prepareGatewayReader(ctx context.Context, adminDSN, path, seed string) error {
	admin, err := mysql.ParseDSN(adminDSN)
	if err != nil || admin.DBName == "" {
		return errors.New("Gateway requires a named MySQL database")
	}
	reader := *admin
	input := path
	if seed != "" {
		input = filepath.Join(seed, "gateway-dsn")
	}
	data, err := os.ReadFile(input)
	if provided := os.Getenv("AEGISOPS_GATEWAY_STORE_DSN"); provided != "" {
		data, err = []byte(provided), nil
	}
	if err == nil {
		configured, parseErr := mysql.ParseDSN(string(data))
		if parseErr != nil || configured.DBName != admin.DBName || configured.Addr != admin.Addr || configured.User == admin.User {
			return errors.New("existing Gateway DSN does not match the database or uses the API account")
		}
		if err := checkGatewayReader(ctx, string(data)); err != nil {
			return err
		}
		return os.WriteFile(path, data, 0o600)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	reader.User, reader.Passwd = "aops_gw_"+strings.ToLower(rand.Text()[:10]), rand.Text()
	if seed != "" {
		password, err := os.ReadFile(filepath.Join(seed, "gateway-password"))
		if err != nil || len(password) < 26 {
			return errors.New("Gateway installation password is missing")
		}
		digest := sha256.Sum256(password)
		reader.User, reader.Passwd = "aops_gw_"+hex.EncodeToString(digest[:8]), string(password)
		if checkGatewayReader(ctx, reader.FormatDSN()) == nil {
			return os.WriteFile(path, []byte(reader.FormatDSN()), 0o600)
		}
	}
	// CREATE USER does not accept a prepared-statement password placeholder.
	// Use the driver's SQL-mode-aware parameter escaping, never string quoting.
	provisioner := *admin
	provisioner.InterpolateParams = true
	db, err := sql.Open("mysql", provisioner.FormatDSN())
	if err != nil {
		return errors.New("cannot open MySQL deployment connection")
	}
	defer db.Close()
	// Parameters carry the password; credentials never appear in diagnostics.
	account := "'" + reader.User + "'@'%'"
	if _, err := db.ExecContext(ctx, "CREATE USER "+account+" IDENTIFIED BY ?", reader.Passwd); err != nil {
		return errors.New("cannot create Gateway reader; configure GATEWAY_MYSQL_SECRET with a DBA-provisioned SELECT-only account")
	}
	complete := false
	defer func() {
		if !complete {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			_, _ = db.ExecContext(cleanup, "DROP USER "+account)
		}
	}()
	schema := gatewayGrantSchema(admin.DBName)
	if _, err := db.ExecContext(ctx, "GRANT SELECT ON "+schema+".* TO "+account); err != nil {
		return errors.New("cannot grant Gateway database read access")
	}
	if err := checkGatewayReader(ctx, reader.FormatDSN()); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(reader.FormatDSN()), 0o600); err != nil {
		return err
	}
	complete = true
	return nil
}

func checkGatewayReader(ctx context.Context, dsn string) error {
	configured, err := mysql.ParseDSN(dsn)
	if err != nil || configured.DBName == "" {
		return errors.New("invalid Gateway database connection")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return errors.New("invalid Gateway database connection")
	}
	defer db.Close()
	var lowerCase int
	if err := db.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&lowerCase); err != nil {
		return errors.New("cannot verify Gateway database name semantics")
	}
	rows, err := db.QueryContext(ctx, "SHOW GRANTS")
	if err != nil {
		return errors.New("cannot verify Gateway database grants")
	}
	defer rows.Close()
	read := false
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return errors.New("cannot read Gateway database grants")
		}
		if strings.HasPrefix(grant, "GRANT USAGE ON *.* TO ") {
			continue
		}
		prefix := "GRANT SELECT ON " + gatewayGrantSchema(configured.DBName) + ".* TO "
		grantOption := strings.Contains(strings.ToUpper(grant), "WITH GRANT OPTION")
		if lowerCase != 0 {
			grant, prefix = strings.ToLower(grant), strings.ToLower(prefix)
		}
		if !strings.HasPrefix(grant, prefix) || grantOption {
			return errors.New("Gateway database account must have SELECT-only grants without roles or grant option")
		}
		read = true
	}
	if rows.Err() != nil || !read {
		return errors.New("Gateway database read access is missing")
	}
	return nil
}

func gatewayGrantSchema(name string) string {
	name = strings.NewReplacer("\\", "\\\\", "_", "\\_", "%", "\\%", "`", "``").Replace(name)
	return "`" + name + "`"
}
