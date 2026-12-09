package cmd

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/jdx/go-netrc"
	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/bsr"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/pbufio/pbuf-registry/internal/cli/modules"
	"github.com/pbufio/pbuf-registry/internal/cli/registry"
	"github.com/pbufio/pbuf-registry/internal/mcp"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

type lazyClientConn struct {
	get func() (*grpc.ClientConn, error)
}

func (l *lazyClientConn) Invoke(ctx context.Context, method string, args any, reply any, opts ...grpc.CallOption) error {
	conn, err := l.get()
	if err != nil {
		return err
	}
	return conn.Invoke(ctx, method, args, reply, opts...)
}

func (l *lazyClientConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	conn, err := l.get()
	if err != nil {
		return nil, err
	}
	return conn.NewStream(ctx, desc, method, opts...)
}

// NewRootCmd creates cobra root command via function
func NewRootCmd() *cobra.Command {
	modulesConfig := &model.Config{}
	var (
		configOnce     sync.Once
		configNotFound bool
		fileConfigErr  error
		configErr      error
	)
	loadConfig := func() {
		configOnce.Do(func() {
			file, readErr := os.ReadFile(model.PbufConfigFilename)
			configNotFound = os.IsNotExist(readErr)
			if readErr != nil && !configNotFound {
				fileConfigErr = fmt.Errorf("failed to read %s file: %w", model.PbufConfigFilename, readErr)
				configErr = fileConfigErr
			} else if !configNotFound {
				parsed, err := modules.NewConfig(file)
				if err != nil {
					fileConfigErr = fmt.Errorf("failed to parse %s: %w", model.PbufConfigFilename, err)
					configErr = fileConfigErr
				} else {
					*modulesConfig = *parsed
				}
			}

			if envRegistryAddr := os.Getenv("PBUF_REGISTRY_ADDR"); envRegistryAddr != "" {
				modulesConfig.Registry.Addr = envRegistryAddr
			}
			if rawInsecure := strings.TrimSpace(os.Getenv("PBUF_REGISTRY_INSECURE")); rawInsecure != "" && modulesConfig.Registry.Addr != "" {
				val, err := strconv.ParseBool(rawInsecure)
				if err != nil {
					if configErr == nil {
						configErr = fmt.Errorf("invalid PBUF_REGISTRY_INSECURE value %q: %w", rawInsecure, err)
					}
				} else {
					modulesConfig.Registry.Insecure = val
				}
			}
		})
	}

	var (
		netrcOnce sync.Once
		netrcAuth *netrc.Netrc
	)
	loadNetrc := func() *netrc.Netrc {
		netrcOnce.Do(func() {
			usr, err := user.Current()
			if err == nil {
				netrcAuth, _ = netrc.Parse(filepath.Join(usr.HomeDir, ".netrc"))
				// Ignore error if .netrc doesn't exist - auth command will create it
			} else {
				log.Printf("failed to fetch current user: %v", err)
			}
		})
		return netrcAuth
	}

	var (
		connOnce sync.Once
		grpcConn *grpc.ClientConn
		connErr  error
	)
	ensureConn := func() (*grpc.ClientConn, error) {
		connOnce.Do(func() {
			loadConfig()
			auth := loadNetrc()
			if modulesConfig.Registry.Insecure {
				grpcConn, connErr = registry.NewInsecureConn(modulesConfig, auth)
			} else {
				grpcConn, connErr = registry.NewSecureConn(modulesConfig, auth)
			}
		})
		return grpcConn, connErr
	}

	// create root command
	rootCmd := &cobra.Command{
		Use:   "pbuf",
		Short: "PowerBuf CLI",
		Long:  "PowerBuf CLI is a command line interface for PowerBuf",
		RunE: func(cmd *cobra.Command, args []string) error {
			loadConfig()
			if configNotFound {
				log.Printf("no %s file found. please use `init` command", model.PbufConfigFilename)
			}

			return cmd.Help()
		},
	}

	// enable `pbuf --version` alongside the `pbuf version` subcommand
	rootCmd.Version = buildInfo().Version
	rootCmd.SetVersionTemplate("pbuf {{.Version}}\n")

	lazyConn := &lazyClientConn{get: ensureConn}
	registryClient := v1.NewRegistryClient(lazyConn)
	usersClient := v1.NewUserServiceClient(lazyConn)
	driftClient := v1.NewDriftServiceClient(lazyConn)
	metadataClient := v1.NewMetadataServiceClient(lazyConn)

	requireRegistry := func(cmd *cobra.Command, _ []string) error {
		if cmd.HasSubCommands() {
			return nil
		}
		if help, _ := cmd.Flags().GetBool("help"); help {
			return nil
		}
		loadConfig()
		if configErr != nil {
			return configErr
		}
		if !modulesConfig.HasRegistry() {
			return fmt.Errorf("no registry configured: run 'pbuf init' or set PBUF_REGISTRY_ADDR")
		}
		_, err := ensureConn()
		return err
	}

	vendorCmd := newVendorCmd(modulesConfig, loadNetrc, registryClient)
	vendorCmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if help, _ := cmd.Flags().GetBool("help"); help {
			return nil
		}
		loadConfig()
		if configErr != nil {
			return configErr
		}
		if configNotFound {
			return fmt.Errorf("no %s file found: run 'pbuf init'", model.PbufConfigFilename)
		}
		if modulesConfig.HasRegistry() {
			_, err := ensureConn()
			return err
		}
		return nil
	}

	authCmd := NewAuthCmd(modulesConfig, nil, nil)
	authCmd.PreRun = func(_ *cobra.Command, _ []string) { loadConfig() }

	loginCmd := NewLoginCmd(modulesConfig, nil, nil)
	loginCmd.PreRun = func(_ *cobra.Command, _ []string) { loadConfig() }

	// lint runs fully offline: it only needs export.paths from pbuf.yaml when no
	// explicit paths are passed and never requires a configured registry.
	lintCmd := NewLintCmd(modulesConfig)
	lintCmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if help, _ := cmd.Flags().GetBool("help"); help || len(args) > 0 {
			return nil
		}
		loadConfig()
		return fileConfigErr
	}

	registryCmds := []*cobra.Command{
		NewModuleCmd(modulesConfig, registryClient),
		NewUsersCmd(modulesConfig, usersClient),
		NewDriftCmd(modulesConfig, driftClient, registryClient),
		NewMetadataCmd(modulesConfig, metadataClient),
		NewMCPCmd(registryClient, metadataClient, driftClient, modulesConfig),
	}
	for _, c := range registryCmds {
		c.PersistentPreRunE = requireRegistry
	}

	rootCmd.AddCommand(CreateInitCmd())
	rootCmd.AddCommand(NewVersionCmd())
	rootCmd.AddCommand(authCmd)
	rootCmd.AddCommand(loginCmd)
	rootCmd.AddCommand(vendorCmd)
	rootCmd.AddCommand(lintCmd)
	rootCmd.AddCommand(registryCmds...)

	return rootCmd
}

// NewMCPCmd creates the `pbuf mcp` command running the MCP server over stdio.
func NewMCPCmd(registryClient v1.RegistryClient, metadataClient v1.MetadataServiceClient, driftClient v1.DriftServiceClient, configs ...*model.Config) *cobra.Command {
	var cfg *model.Config
	if len(configs) > 0 {
		cfg = configs[0]
	}
	return &cobra.Command{
		Use:   "mcp",
		Short: "Start MCP server over stdio",
		Long:  "Start a Model Context Protocol (MCP) server over stdio for AI coding assistants",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			prevLogOut := log.Writer()
			log.SetOutput(cmd.ErrOrStderr())
			defer log.SetOutput(prevLogOut)

			srv := mcp.NewServer(registryClient, metadataClient, driftClient)
			registerLocalMCPTools(srv, cfg, registryClient)
			return srv.ServeStdio(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

func NewAuthCmd(config *model.Config, usr *user.User, auth *netrc.Netrc) *cobra.Command {
	return &cobra.Command{
		Use:   "auth [token]",
		Short: "Auth",
		Long:  "Auth is a command to setup .netrc file with auth token",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			if err := saveTokenToNetrc(config, usr, auth, args[0]); err != nil {
				log.Fatalf("failed to save .netrc file: %v", err)
			}
		},
	}
}

func NewModuleCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create module command
	moduleCmd := &cobra.Command{
		Use:   "modules",
		Short: "Modules",
		Long:  "Modules is a command to manage modules",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	// add subcommands
	moduleCmd.AddCommand(NewRegisterModuleCmd(config, client))
	moduleCmd.AddCommand(NewPushModuleCmd(config, client))
	moduleCmd.AddCommand(NewDeleteTagCmd(config, client))
	moduleCmd.AddCommand(NewDeleteModuleCmd(config, client))

	moduleCmd.AddCommand(NewListModulesCmd(config, client))
	moduleCmd.AddCommand(NewGetModuleCmd(config, client))

	moduleCmd.AddCommand(NewModuleUpdateCmd(config, client))

	return moduleCmd
}

func NewRegisterModuleCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create register module command
	registerModuleCmd := &cobra.Command{
		Use:   "register [module_name]",
		Short: "Register",
		Long:  "Register is a command to register modules",
		Args:  cobra.RangeArgs(0, 1),
		Run: func(cmd *cobra.Command, args []string) {
			moduleName := config.Name
			if len(args) > 0 && args[0] != "" {
				moduleName = args[0]
			}
			if moduleName == "" {
				log.Fatalf("module name is required. see pbuf.yaml reference")
			}

			module, err := client.RegisterModule(cmd.Context(), &v1.RegisterModuleRequest{
				Name: moduleName,
			})

			if err != nil {
				log.Fatalf("failed to register: %v", err)
			}

			log.Printf("module %s successfully registered", module.Name)
		},
	}

	return registerModuleCmd
}

func NewPushModuleCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create push module command
	pushModuleCmd := &cobra.Command{
		Use:           "push [tag] [flags]",
		Short:         "Push",
		Long:          "Push is a command to push modules",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			moduleName := strings.TrimSpace(config.Name)
			if moduleName == "" {
				return fmt.Errorf("module name is required. see pbuf.yaml reference")
			}

			tag := strings.TrimSpace(args[0])
			if tag == "" {
				return fmt.Errorf("tag is required")
			}

			isDraft, err := cmd.Flags().GetBool("draft")
			if err != nil {
				return fmt.Errorf("failed to get draft flag: %w", err)
			}

			protoFiles, err := registry.CollectProtoFilesInDirs(config.Export.Paths)
			if err != nil {
				return fmt.Errorf("failed to collect proto files: %w", err)
			}

			var dependencies []*v1.Dependency
			for _, dependency := range config.Modules {
				if dependency == nil {
					continue
				}
				depName := strings.TrimSpace(dependency.Name)
				depRepo := strings.TrimSpace(dependency.Repository)
				if depName != "" && depRepo == "" && !bsr.IsBSRModule(&model.Module{Name: depName, Repository: depRepo}) {
					depTag := strings.TrimSpace(dependency.Tag)
					if depTag == "" {
						return fmt.Errorf("dependency %q in pbuf.yaml is missing a tag", depName)
					}
					dependencies = append(dependencies, &v1.Dependency{
						Name: depName,
						Tag:  depTag,
					})
				}
			}

			log.Printf("pushing module %s with tag %s", moduleName, tag)

			module, err := client.PushModule(cmd.Context(), &v1.PushModuleRequest{
				ModuleName:   moduleName,
				Tag:          tag,
				Protofiles:   protoFiles,
				Dependencies: dependencies,
				IsDraft:      isDraft,
			})
			if err != nil {
				return fmt.Errorf("failed to push: %w", err)
			}

			log.Printf("module %s successfully pushed", module.Name)
			return nil
		},
	}

	pushModuleCmd.PersistentFlags().Bool("draft", false, "push draft module")

	return pushModuleCmd
}

func NewDeleteTagCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create delete tag command
	deleteTagCmd := &cobra.Command{
		Use:   "delete-tag [tag]",
		Short: "Delete tag",
		Long:  "Delete tag is a command to delete tags",
		Args:  cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			if config.Name == "" {
				log.Fatalf("module name is required. see pbuf.yaml reference")
			}

			tag := args[0]

			if tag == "" {
				log.Fatalf("tag is required")
			}

			_, err := client.DeleteModuleTag(cmd.Context(), &v1.DeleteModuleTagRequest{
				Name: config.Name,
				Tag:  tag,
			})

			if err != nil {
				log.Fatalf("failed to delete tag: %v", err)
			}

			log.Printf("tag %s successfully deleted", tag)
		},
	}

	return deleteTagCmd
}

func NewDeleteModuleCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create delete module command
	deleteModuleCmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete",
		Long:  "Delete is a command to delete modules",
		Args:  cobra.ExactArgs(0),
		Run: func(cmd *cobra.Command, args []string) {
			if config.Name == "" {
				log.Fatalf("module name is required. see pbuf.yaml reference")
			}

			_, err := client.DeleteModule(cmd.Context(), &v1.DeleteModuleRequest{
				Name: config.Name,
			})

			if err != nil {
				log.Fatalf("failed to delete: %v", err)
			}

			log.Printf("module %s successfully deleted", config.Name)
		},
	}

	return deleteModuleCmd
}

type moduleDetailsOutput struct {
	Module       *v1.Module       `json:"module"`
	Dependencies []*v1.Dependency `json:"dependencies"`
}

func parseOutputFormat(cmd *cobra.Command) (string, error) {
	return parseFlagFormat(cmd, "output")
}

func parseFlagFormat(cmd *cobra.Command, flagName string) (string, error) {
	flags := cmd.Flags()
	raw, err := flags.GetString(flagName)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(raw) == "" {
		raw = flags.Lookup(flagName).DefValue
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "table", "":
		return "table", nil
	case "json":
		return "json", nil
	default:
		return "", fmt.Errorf("invalid --%s value %q (must be table or json)", flagName, raw)
	}
}

func joinOrDash(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ", ")
}

// NewGetModuleCmd creates cobra command for get module
func NewGetModuleCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	getModuleCmd := &cobra.Command{
		Use:   "get [module_name]",
		Short: "Get",
		Long:  "Get is a command to get modules",
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			outputFormat, err := parseOutputFormat(cmd)
			if err != nil {
				return err
			}

			var moduleName string
			if len(args) > 0 && args[0] != "" {
				moduleName = args[0]
			} else if config != nil {
				moduleName = config.Name
			}
			if moduleName == "" {
				return fmt.Errorf("module name is required. see pbuf.yaml reference")
			}

			module, err := client.GetModule(cmd.Context(), &v1.GetModuleRequest{
				Name:             moduleName,
				IncludeDraftTags: true,
			})
			if err != nil {
				return fmt.Errorf("failed to get: %w", err)
			}

			moduleDependencies, err := client.GetModuleDependencies(cmd.Context(), &v1.GetModuleDependenciesRequest{
				Name: moduleName,
			})
			if err != nil {
				return fmt.Errorf("failed to fetch dependencies: %w", err)
			}

			return renderModuleDetails(cmd.OutOrStdout(), module, moduleDependencies.GetDependencies(), outputFormat)
		},
	}

	getModuleCmd.Flags().StringP("output", "o", "table", "output format: table|json")
	return getModuleCmd
}

func renderModuleDetails(w io.Writer, module *v1.Module, dependencies []*v1.Dependency, outputFormat string) error {
	if outputFormat == "json" {
		deps := dependencies
		if deps == nil {
			deps = []*v1.Dependency{}
		}
		return printJSON(w, moduleDetailsOutput{
			Module:       module,
			Dependencies: deps,
		})
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintf(tw, "NAME:\t%s\n", module.GetName()); err != nil {
		return err
	}
	if module.GetId() != "" {
		if _, err := fmt.Fprintf(tw, "ID:\t%s\n", module.GetId()); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(tw, "TAGS:\t%s\n", joinOrDash(module.GetTags())); err != nil {
		return err
	}
	if len(module.GetDraftTags()) > 0 {
		if _, err := fmt.Fprintf(tw, "DRAFT TAGS:\t%s\n", strings.Join(module.GetDraftTags(), ", ")); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(tw, "PACKAGES:\t%s\n", joinOrDash(module.GetPackages())); err != nil {
		return err
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if len(dependencies) == 0 {
		_, err := fmt.Fprintln(w, "\nDependencies: none")
		return err
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return err
	}

	depTW := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(depTW, "DEPENDENCY\tTAG\tTYPE"); err != nil {
		return err
	}
	for _, dep := range dependencies {
		depType := dep.GetDependencyType()
		if depType == "" {
			depType = "direct"
		}
		if _, err := fmt.Fprintf(depTW, "%s\t%s\t%s\n", dep.GetName(), dep.GetTag(), depType); err != nil {
			return err
		}
	}
	return depTW.Flush()
}

// NewListModulesCmd creates cobra command for list modules
func NewListModulesCmd(_ *model.Config, client v1.RegistryClient) *cobra.Command {
	listModulesCmd := &cobra.Command{
		Use:   "list",
		Short: "List",
		Long:  "List is a command to list modules",
		Args:  cobra.ExactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			outputFormat, err := parseOutputFormat(cmd)
			if err != nil {
				return err
			}

			pageSize, err := cmd.Flags().GetInt32("page-size")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("page-size") && pageSize <= 0 {
				return fmt.Errorf("--page-size must be positive")
			}

			pageToken, err := cmd.Flags().GetString("page-token")
			if err != nil {
				return err
			}

			fetchAll, err := cmd.Flags().GetBool("all")
			if err != nil {
				return err
			}

			var modulesList *v1.ListModulesResponse
			if fetchAll {
				const maxPages = 1000
				var allModules []*v1.Module
				seen := map[string]struct{}{pageToken: {}}
				curToken := pageToken
				for page := 0; ; page++ {
					if page >= maxPages {
						return fmt.Errorf("aborted after %d pages; increase --page-size", maxPages)
					}
					resp, err := client.ListModules(cmd.Context(), &v1.ListModulesRequest{
						PageSize:  pageSize,
						PageToken: curToken,
					})
					if err != nil {
						return fmt.Errorf("failed to fetch modules list: %w", err)
					}
					allModules = append(allModules, resp.GetModules()...)
					next := resp.GetNextPageToken()
					if next == "" {
						break
					}
					if _, dup := seen[next]; dup {
						return fmt.Errorf("pagination cycle detected at token %q", next)
					}
					seen[next] = struct{}{}
					curToken = next
				}
				modulesList = &v1.ListModulesResponse{Modules: allModules}
			} else {
				resp, err := client.ListModules(cmd.Context(), &v1.ListModulesRequest{
					PageSize:  pageSize,
					PageToken: pageToken,
				})
				if err != nil {
					return fmt.Errorf("failed to fetch modules list: %w", err)
				}
				modulesList = resp
			}

			return renderModulesList(cmd.OutOrStdout(), modulesList, outputFormat)
		},
	}

	listModulesCmd.Flags().StringP("output", "o", "table", "output format: table|json")
	listModulesCmd.Flags().Int32("page-size", 50, "max number of modules per page")
	listModulesCmd.Flags().String("page-token", "", "page token for pagination")
	listModulesCmd.Flags().Bool("all", false, "fetch all pages of modules")
	return listModulesCmd
}

func renderModulesList(w io.Writer, modulesList *v1.ListModulesResponse, outputFormat string) error {
	if outputFormat == "json" {
		return printJSON(w, modulesList)
	}

	modules := modulesList.GetModules()
	if len(modules) == 0 {
		_, err := fmt.Fprintln(w, "No modules found.")
		return err
	}

	hasTags := false
	for _, mod := range modules {
		if len(mod.GetTags()) > 0 {
			hasTags = true
			break
		}
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if hasTags {
		if _, err := fmt.Fprintln(tw, "NAME\tID\tLATEST TAG\tTAGS"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintln(tw, "NAME\tID"); err != nil {
			return err
		}
	}
	for _, mod := range modules {
		modID := mod.GetId()
		if modID == "" {
			modID = "-"
		}
		if hasTags {
			latestTag := "-"
			if len(mod.GetTags()) > 0 {
				latestTag = mod.GetTags()[0]
			}
			if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", mod.GetName(), modID, latestTag, joinOrDash(mod.GetTags())); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(tw, "%s\t%s\n", mod.GetName(), modID); err != nil {
				return err
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if modulesList.GetNextPageToken() != "" {
		_, err := fmt.Fprintf(w, "\nNext page token: %s\n", modulesList.GetNextPageToken())
		return err
	}
	return nil
}

func NewModuleUpdateCmd(config *model.Config, client v1.RegistryClient) *cobra.Command {
	// create module update command
	moduleUpdateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update",
		Long:  "Update is a command to update modules tags to the latest ones",
		Args:  cobra.ExactArgs(0),
		Run: func(cmd *cobra.Command, args []string) {
			for _, module := range config.Modules {
				if module.Name != "" && module.Repository == "" && !bsr.IsBSRModule(module) {
					moduleWithTags, err := client.GetModule(cmd.Context(), &v1.GetModuleRequest{
						Name: module.Name,
					})

					if err != nil {
						log.Fatalf("failed to get module: %v", err)
					}

					if len(moduleWithTags.Tags) > 0 {
						module.Tag = moduleWithTags.Tags[0]
					}
				}
			}

			err := config.Save()
			if err != nil {
				log.Fatalf("failed to update config. error during saving: %v", err)
			}
		},
	}

	return moduleUpdateCmd
}

func newVendorCmd(modulesConfig *model.Config, getNetrc func() *netrc.Netrc, client v1.RegistryClient) *cobra.Command {
	// create vendor command
	vendorCmd := &cobra.Command{
		Use:   "vendor",
		Short: "Vendor",
		Long: "Vendor is a command to vendor modules. Transitive registry dependencies are limited " +
			"to the .proto files reachable via imports; use --all-transitive to vendor them as whole modules.",
		Run: func(cmd *cobra.Command, args []string) {
			allTransitive, err := cmd.Flags().GetBool("all-transitive")
			if err != nil {
				log.Fatalf("failed to get all-transitive flag: %v", err)
			}
			if err := modules.Vendor(modulesConfig, getNetrc(), client, allTransitive); err != nil {
				log.Fatalf("failed to vendor: %v", err)
			}
		},
	}

	vendorCmd.Flags().Bool("all-transitive", false,
		"vendor transitive registry dependencies as whole modules instead of only the imported files")

	return vendorCmd
}
