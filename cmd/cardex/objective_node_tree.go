package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

type objectiveBriefNode struct {
	ID             string           `json:"id"`
	Parent         string           `json:"parent,omitempty"`
	Layer          model.Layer      `json:"layer"`
	Status         model.NodeStatus `json:"status"`
	InProgress     bool             `json:"in_progress"`
	BlockedReasons []string         `json:"blocked_reasons"`
}

func loadObjectiveNodeTree(ctx context.Context, db *store.Store, obj model.Objective, nodes []model.DesignNode, cards []model.Card, qs []model.Question) ([]objectiveBriefNode, error) {
	tree := make([]objectiveBriefNode, 0, len(nodes))
	if len(nodes) == 0 {
		return tree, nil
	}
	byNode := make(map[string]int, len(nodes))
	design := loop.Deps{Store: db}
	canceled := obj.Status == model.ObjectiveCanceled
	for _, node := range nodes {
		byNode[node.ID] = len(tree)
		row := objectiveBriefNode{
			ID: node.ID, Parent: node.Parent, Layer: node.Layer, Status: node.Status,
			InProgress: !canceled && node.Status != model.NodeFrozen, BlockedReasons: []string{},
		}
		if canceled {
			tree = append(tree, row)
			continue
		}
		if node.Status != model.NodeFrozen {
			for _, q := range node.OpenQuestions {
				if loop.BlocksFreezable(q) {
					row.BlockedReasons = append(row.BlockedReasons, clipBriefText(q.ID+": "+q.Text))
				}
			}
		}
		approval, err := design.PendingFreezeApproval(ctx, obj, node, qs)
		if err != nil {
			return nil, err
		}
		if approval.ID != "" {
			row.BlockedReasons = append(row.BlockedReasons, clipBriefText(approval.ID+": "+approval.Text))
		}
		tree = append(tree, row)
	}
	if canceled {
		return tree, nil
	}
	blockers, err := collectBlockers(ctx, db, obj.ID)
	if err != nil {
		return nil, err
	}
	byCard := make(map[string]blockerRow, len(blockers))
	for _, blocker := range blockers {
		byCard[blocker.ID] = blocker
	}
	for _, c := range cards {
		i, ok := byNode[c.Node]
		if !ok {
			continue
		}
		if blocker, blocked := byCard[c.ID]; blocked {
			tree[i].BlockedReasons = append(tree[i].BlockedReasons, clipBriefText(c.ID+": "+blocker.Reason))
		}
		if hasObjectiveWork([]model.Card{c}) {
			tree[i].InProgress = true
		}
	}
	for _, q := range qs {
		i, ok := byNode[q.Scope]
		if !ok || q.ScopeKind != "node" || q.Kind != model.QuestionBreaker || q.Answer != "" {
			continue
		}
		events, err := db.ListEvents(ctx, "notice:"+q.ID)
		if err != nil {
			return nil, err
		}
		reason := q.Text
		for _, e := range slices.Backward(events) {
			var data struct {
				Kind      model.QuestionKind `json:"kind"`
				Objective string             `json:"objective"`
				Text      string             `json:"text"`
			}
			if e.Type == "notice_due" && json.Unmarshal(e.Data, &data) == nil &&
				data.Kind == q.Kind && data.Objective == obj.ID && data.Text != "" {
				reason = data.Text
				break
			}
		}
		tree[i].BlockedReasons = append(tree[i].BlockedReasons, clipBriefText(q.ID+": "+reason))
	}
	return tree, nil
}

func printObjectiveNodeTree(stdout io.Writer, tree []objectiveBriefNode) {
	fmt.Fprintf(stdout, "node tree\t%d\n", len(tree))
	known := make(map[string]bool, len(tree))
	for _, n := range tree {
		known[n.ID] = true
	}
	children := make(map[string][]objectiveBriefNode)
	for _, n := range tree {
		parent := n.Parent
		if !known[parent] {
			parent = ""
		}
		children[parent] = append(children[parent], n)
	}
	seen := make(map[string]bool, len(tree))
	var printNode func(objectiveBriefNode, string)
	printNode = func(n objectiveBriefNode, indent string) {
		if seen[n.ID] {
			return
		}
		seen[n.ID] = true
		fmt.Fprintf(stdout, "%s%s\t%s\t%s", indent, clipBriefText(n.ID), n.Layer, n.Status)
		if n.InProgress {
			fmt.Fprint(stdout, "\tin_progress")
		}
		if len(n.BlockedReasons) != 0 {
			fmt.Fprintf(stdout, "\tblocked: %s", strings.Join(n.BlockedReasons, "; "))
		}
		fmt.Fprintln(stdout)
		for _, child := range children[n.ID] {
			printNode(child, indent+"  ")
		}
	}
	for _, root := range children[""] {
		printNode(root, "  ")
	}
	for _, n := range tree {
		printNode(n, "  ")
	}
}
