// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package main

import (
	"github.com/GuanceCloud/platypus/pkg/lsp"
	"github.com/GuanceCloud/platypus/pkg/parser"
	"github.com/GuanceCloud/platypus/pkg/vm"
	"github.com/spf13/cobra"
)

func newLSPCmd() *cobra.Command {
	var (
		profile   string
		legacyABI bool
	)

	cmd := &cobra.Command{
		Use:          "lsp",
		Short:        "Start a Language Server Protocol (LSP) server over stdio",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			prof, err := vm.ParseEvalProfile(profile, vm.ProfilePipelineV1)
			if err != nil {
				return err
			}
			abi := parser.LanguageABIWave1
			if legacyABI {
				abi = parser.LanguageABILegacy
			}
			srv := lsp.NewServer(lsp.Options{
				Profile:     prof.String(),
				LanguageABI: abi,
			})
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&profile, "profile", "p", "pipeline", "default VM evaluation profile: pipeline, arbiter")
	cmd.Flags().BoolVar(&legacyABI, "legacy-abi", false, "parse using legacy ABI 1 instead of Wave 1")
	return cmd
}
