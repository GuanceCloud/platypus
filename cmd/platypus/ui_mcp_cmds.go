// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/GuanceCloud/platypus/pkg/mcp"
	"github.com/GuanceCloud/platypus/pkg/playground"
	"github.com/spf13/cobra"
)

var openBrowserFn = openBrowserURL

func addUIMCPCommands(root *cobra.Command) {
	root.AddCommand(newUICmd())
	root.AddCommand(newMCPCmd())
}

func newUICmd() *cobra.Command {
	var (
		addr        string
		openBrowser bool
	)

	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Start the local Platypus Web Playground server",
		RunE: func(cmd *cobra.Command, args []string) error {
			allowNonLoopback := cmd.Flags().Changed("addr")
			srv, err := playground.NewServer(playground.Options{
				Addr:             addr,
				AllowNonLoopback: allowNonLoopback,
			})
			if err != nil {
				return err
			}

			baseCtx := cmd.Context()
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			return srv.ListenAndServe(ctx, func(boundAddr string) {
				urlStr := (&url.URL{Scheme: "http", Host: boundAddr}).String()
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Platypus Playground listening on %s\n", urlStr)
				if openBrowser {
					if openErr := openBrowserFn(urlStr); openErr != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: failed to open browser: %v\n", openErr)
					}
				}
			})
		},
	}

	cmd.Flags().StringVar(&addr, "addr", playground.DefaultAddr, "HTTP listen address (defaults strictly to 127.0.0.1:8787)")
	cmd.Flags().BoolVar(&openBrowser, "open", false, "open the playground URL in the default browser")
	return cmd
}

func newMCPCmd() *cobra.Command {
	var (
		fuel     int64
		maxSteps int
	)

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Start a Model Context Protocol (MCP) stdio JSON-RPC 2.0 server",
		RunE: func(cmd *cobra.Command, args []string) error {
			srv := mcp.NewServer(mcp.ServerOptions{
				DefaultFuel:     fuel,
				DefaultMaxSteps: maxSteps,
			})
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}

	cmd.Flags().Int64Var(&fuel, "fuel", mcp.DefaultFuel, "default VM fuel budget per tool invocation")
	cmd.Flags().IntVar(&maxSteps, "max-steps", mcp.DefaultMaxSteps, "default maximum execution trace steps per invocation")
	return cmd
}

func openBrowserURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("refusing to open non-http URL: %q", rawURL)
	}
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", rawURL) //nolint:gosec // validated local http URL
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL) //nolint:gosec // validated local http URL
	default:
		c = exec.Command("xdg-open", rawURL) //nolint:gosec // validated local http URL
	}
	return c.Start()
}
