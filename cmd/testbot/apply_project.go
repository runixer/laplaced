package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/storage"
)

var applyProjectCmd = &cobra.Command{
	Use:   "apply-project <operation-json>",
	Short: "Apply a manage_project operation directly",
	Long: `Apply one manage_project operation (the same JSON the chat model sends) for the
user, bypassing the LLM. Useful to seed project cards before a scenario:

  testbot apply-project '{"action":"create","title":"Kitchen","set":[{"section":"budget","label":"total","value":"600k","source":"user"}]}'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		tb := getTestBot(cmd)
		if tb == nil {
			return fmt.Errorf("testbot not initialized")
		}
		svc := tb.services.ProjectService
		if svc == nil {
			return fmt.Errorf("projects are disabled in this config")
		}
		var op projects.Operation
		if err := json.Unmarshal([]byte(args[0]), &op); err != nil {
			return fmt.Errorf("parse operation: %w", err)
		}
		res, err := svc.Apply(context.Background(), getUserID(cmd), storage.ProjectActorModel, op)
		if err != nil {
			return err
		}
		fmt.Println(res.Text)
		return nil
	},
}

func init() {
	rootCmd.AddCommand(applyProjectCmd)
}
