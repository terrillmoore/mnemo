// Package cmd implements all mnemo CLI commands using cobra.
//
// Command tree:
//
//	mnemo index       — Scan and index AI tool session history
//	mnemo search      — Full-text search across all indexed sessions
//	mnemo recent      — List recent sessions
//	mnemo context     — Generate markdown context summary for a project
//	mnemo blocks      — Show 5-hour usage windows (Claude rate limit tracking)
//	mnemo projects    — Manage tracked project directories
//	mnemo add         — Index documentation/notes as a knowledge source
//	mnemo tools       — Detect installed AI coding tools
//	mnemo serve       — Start MCP server for Claude Desktop/Code integration
//	mnemo install     — Install plugins for Claude Code/Desktop and OpenCode
//	mnemo onboarding  — Run the interactive first-run experience
//	mnemo configure   — Set context injection mode (off/helper/assistant)
//	mnemo version     — Print version info
package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Pilan-AI/mnemo/internal/db"
	"github.com/spf13/cobra"
)

var configureCmd = &cobra.Command{
	Use:   "configure",
	Short: "Set mnemo injection mode (off/helper/assistant)",
	Long: `Configure mnemo's context injection behavior.

Available modes:
  off       - No auto-injection
  helper    - Keyword-based filtering (code/debug only)
  assistant - Inject context for every message`,
	Args: cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		if len(args) == 0 {
			fmt.Println("Usage: mnemo configure <mode>")
			fmt.Println("Available modes: off, helper, assistant")
			return
		}
		mode := strings.ToLower(args[0])

		homeDir, err := os.UserHomeDir()
		if err != nil {
			fmt.Printf("Error: cannot determine home directory: %v\n", err)
			os.Exit(1)
		}
		mnemoDir := filepath.Join(homeDir, ".mnemo")

		if err := os.MkdirAll(mnemoDir, 0700); err != nil {
			fmt.Printf("Error creating config directory: %v\n", err)
			os.Exit(1)
		}

		validModes := map[string]bool{
			"off":       true,
			"helper":    true,
			"assistant": true,
		}

		if !validModes[mode] {
			fmt.Printf("Invalid mode: %s\n", mode)
			fmt.Println("Available modes: off, helper, assistant")
			os.Exit(1)
		}

		configPath := filepath.Join(mnemoDir, "config.json")

		// Read existing config to preserve other fields
		existing := make(map[string]any)
		if data, err := os.ReadFile(configPath); err == nil {
			_ = json.Unmarshal(data, &existing)
		}

		// Merge injection_mode into existing config
		existing["injection_mode"] = mode

		data, err := json.MarshalIndent(existing, "", "  ")
		if err != nil {
			fmt.Printf("Error encoding config: %v\n", err)
			os.Exit(1)
		}

		if err := os.WriteFile(configPath, data, 0644); err != nil {
			fmt.Printf("Error saving config: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("mnemo injection mode set to: %s\n", mode)
		fmt.Println()
		modeDescriptions := map[string]string{
			"off":       "No auto-injection. Use /remember or /recall manually.",
			"helper":    "Injects context only for code/debug prompts (keyword-filtered).",
			"assistant": "Injects relevant context with every prompt.",
		}
		fmt.Printf("  %s\n", modeDescriptions[mode])
		fmt.Println("\nRestart your AI tool (Claude Code / OpenCode) to apply changes.")
	},
}

var rootCmd = &cobra.Command{
	Use:   "mnemo",
	Short: "Memory for AI-assisted development",
	Long: `mnemo - Memory for AI-assisted development

The faintest ink is more powerful than the strongest memory.
Index your past to build your future.

Your AI coding sessions — indexed, searchable, never forgotten.`,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		if skipOnboarding(cmd) {
			return
		}

		// First run: trigger onboarding if no database exists
		dbPath, err := db.Path()
		if err != nil {
			return
		}
		if !pathExists(dbPath) {
			runOnboarding()
		}
	},
}

// skipOnboarding reports whether cmd must run without the first-run
// onboarding, even when no database exists.
//
// Onboarding is an index run with a banner and a one-month cutoff, so the
// commands below never want it:
//
//   - index is the indexer itself. Onboarding ahead of it set indexCutoff to
//     one month, so the first index run on a fresh database (an archive
//     host's, say) silently skipped every older session.
//   - serve and migrate may not create a database. serve is an MCP server,
//     run non-interactively and, on an archive host, under a forced ssh
//     command: onboarding there would scan the host for AI tools and index
//     whatever it found, on behalf of a remote client, as a service account.
//     migrate reports on and repairs an existing database; conjuring an empty
//     one hides the fact that the database you meant is not there.
//
// A --non-interactive run skips onboarding too: nobody is watching the
// banner, and a scripted caller that wants an index asks for one.
func skipOnboarding(cmd *cobra.Command) bool {
	switch cmd.Name() {
	case "onboarding", "version", "help", "completion", "status", "inject", "serve", "proxy", "migrate", "host", "index":
		return true
	}
	if flag, err := cmd.Flags().GetBool("non-interactive"); err == nil && flag {
		return true
	}
	return false
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.AddCommand(configureCmd)
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.PersistentFlags().Bool("non-interactive", false, "Disable interactive prompts (for CI/headless)")
}

// IsHeadless returns true if running in a non-interactive environment
// (CI, non-terminal stdin, or explicit flag/env var).
func IsHeadless(cmd *cobra.Command) bool {
	if cmd != nil {
		if flag, _ := cmd.Flags().GetBool("non-interactive"); flag {
			return true
		}
	}
	if os.Getenv("CI") != "" || os.Getenv("MNEMO_HEADLESS") != "" {
		return true
	}
	stat, err := os.Stdin.Stat()
	if err != nil {
		return true
	}
	return (stat.Mode() & os.ModeCharDevice) == 0
}
