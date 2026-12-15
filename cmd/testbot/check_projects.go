package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/runixer/laplaced/internal/projects"
)

var checkProjectsCmd = &cobra.Command{
	Use:   "check-projects",
	Short: "Check project cards in database",
	Long: `Display the user's project cards (every status), each rendered as the model
sees it, with the most recent change-log entries.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		format := mustGetString(cmd, "format")
		isJSON := format == "json"

		tb := getTestBot(cmd)
		if tb == nil {
			return outputCheckError("testbot not initialized", isJSON)
		}
		ctx := context.Background()
		userID := getUserID(cmd)

		list, err := tb.store.ListProjects(ctx, userID)
		if err != nil {
			return outputCheckError(fmt.Sprintf("failed to list projects: %v", err), isJSON)
		}
		type cardOut struct {
			Card   string   `json:"card"`
			Events []string `json:"events"`
		}
		var cards []cardOut
		for _, p := range list {
			entries, err := tb.store.GetProjectEntries(ctx, userID, p.ID)
			if err != nil {
				return outputCheckError(fmt.Sprintf("failed to load entries: %v", err), isJSON)
			}
			events, err := tb.store.GetProjectEvents(ctx, userID, p.ID, 10)
			if err != nil {
				return outputCheckError(fmt.Sprintf("failed to load events: %v", err), isJSON)
			}
			out := cardOut{Card: projects.RenderCard(projects.Card{Project: p, Entries: entries})}
			for _, ev := range events {
				line := fmt.Sprintf("%s %s %s/%s", ev.Actor, ev.Op, ev.Section, ev.Label)
				if ev.OldValue != nil {
					line += " old=" + *ev.OldValue
				}
				if ev.NewValue != nil {
					line += " new=" + *ev.NewValue
				}
				if ev.Reason != "" {
					line += " reason=" + ev.Reason
				}
				out.Events = append(out.Events, line)
			}
			cards = append(cards, out)
		}

		if isJSON {
			return outputCheckJSON(map[string]interface{}{
				"type":  "projects",
				"count": len(cards),
				"data":  cards,
			})
		}
		fmt.Printf("Projects for user %s: %d\n", userID, len(cards))
		for _, c := range cards {
			fmt.Println()
			fmt.Println(c.Card)
			for _, e := range c.Events {
				fmt.Println("  ·", e)
			}
		}
		return nil
	},
}

func init() {
	checkProjectsCmd.Flags().StringP("format", "f", "text", "Output format: text, json")
	rootCmd.AddCommand(checkProjectsCmd)
}
