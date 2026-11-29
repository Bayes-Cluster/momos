package k3s

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Bayes-Cluster/momos/internal/engine"
	"github.com/Bayes-Cluster/momos/internal/transport"
)

const metadataAnnotation = "momos.io/node-metadata"

type nodeTaint struct {
	Key       string `json:"key"`
	Value     string `json:"value,omitempty"`
	Effect    string `json:"effect"`
	TimeAdded string `json:"timeAdded,omitempty"`
}

func (t nodeTaint) identifier() string { return t.Key + ":" + t.Effect }

type managedMetadata struct {
	Labels map[string]string `json:"labels,omitempty"`
	Taints []nodeTaint       `json:"taints,omitempty"`
}

func (*Engine) ReconcileNodeMetadata(ctx context.Context, host transport.Runner, node engine.NodeSpec) error {
	desired := managedMetadata{Labels: node.Labels}
	desiredTaints := make(map[string]nodeTaint, len(node.Taints))
	for _, item := range node.Taints {
		keyValue, effect, ok := strings.Cut(item, ":")
		key, value, _ := strings.Cut(keyValue, "=")
		if !ok || key == "" || (effect != "NoSchedule" && effect != "PreferNoSchedule" && effect != "NoExecute") {
			return fmt.Errorf("invalid Kubernetes taint %q", item)
		}
		taint := nodeTaint{Key: key, Value: value, Effect: effect}
		if _, exists := desiredTaints[taint.identifier()]; exists {
			return fmt.Errorf("duplicate Kubernetes taint %q", taint.identifier())
		}
		desired.Taints = append(desired.Taints, taint)
		desiredTaints[taint.identifier()] = taint
	}

	name := quote(node.Name)
	result, err := checked(ctx, host, "inspect node labels and taints", kubectl+" get node "+name+" -o json")
	if err != nil {
		return err
	}
	var current struct {
		Metadata struct {
			ResourceVersion string
			Labels          map[string]string
			Annotations     map[string]string
		}
		Spec struct{ Taints []nodeTaint }
	}
	if err := json.Unmarshal([]byte(result.Stdout), &current); err != nil {
		return fmt.Errorf("decode node metadata: %w", err)
	}
	if current.Metadata.ResourceVersion == "" {
		return fmt.Errorf("node %q has no resourceVersion", node.Name)
	}
	previousJSON := current.Metadata.Annotations[metadataAnnotation]
	var previous managedMetadata
	if previousJSON != "" {
		if err := json.Unmarshal([]byte(previousJSON), &previous); err != nil {
			return fmt.Errorf("decode managed node metadata for %q: %w", node.Name, err)
		}
	}
	if previousJSON == "" && len(node.Labels) == 0 && len(node.Taints) == 0 {
		return nil
	}
	desiredJSON, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	metadata := map[string]any{"resourceVersion": current.Metadata.ResourceVersion}
	if previousJSON != string(desiredJSON) {
		metadata["annotations"] = map[string]string{metadataAnnotation: string(desiredJSON)}
	}
	labels := make(map[string]any)
	for key, value := range previous.Labels {
		if _, retained := node.Labels[key]; retained {
			continue
		}
		if actual, ok := current.Metadata.Labels[key]; ok && actual == value {
			labels[key] = nil
		}
	}
	for key, value := range node.Labels {
		if actual, ok := current.Metadata.Labels[key]; !ok || actual != value {
			labels[key] = value
		}
	}
	if len(labels) > 0 {
		metadata["labels"] = labels
	}
	patch := map[string]any{"metadata": metadata}
	if taints := mergeTaints(current.Spec.Taints, previous.Taints, desired.Taints, desiredTaints); !slices.Equal(taints, current.Spec.Taints) {
		patch["spec"] = map[string]any{"taints": taints}
	}
	if len(metadata) == 1 && len(patch) == 1 {
		return nil
	}
	payload, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = checked(ctx, host, "reconcile node labels and taints", kubectl+" patch node "+name+" --type=merge --patch "+quote(string(payload)))
	return err
}

func mergeTaints(current, previous, desired []nodeTaint, desiredByID map[string]nodeTaint) []nodeTaint {
	previousByID := make(map[string]nodeTaint, len(previous))
	for _, taint := range previous {
		previousByID[taint.identifier()] = taint
	}
	seen := make(map[string]bool, len(current))
	merged := make([]nodeTaint, 0, len(current)+len(desired))
	for _, taint := range current {
		id := taint.identifier()
		if value, ok := desiredByID[id]; ok {
			seen[id] = true
			if value.Value != taint.Value {
				taint = value
			}
		} else if old, owned := previousByID[id]; owned && old.Value == taint.Value {
			continue
		}
		merged = append(merged, taint)
	}
	for _, taint := range desired {
		if !seen[taint.identifier()] {
			merged = append(merged, taint)
		}
	}
	return merged
}
