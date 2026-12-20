// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package swarmops

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"swarmshell/client/internal/swarmapi"

	units "github.com/docker/go-units"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// Service edits (scale, ports, labels) are manager-API ServiceUpdate operations
// — read the current spec, mutate it, update. Each triggers a rolling update /
// reconciliation of the service's tasks.

// updateServiceSpec fetches a service by name, applies mutate to its spec, and
// pushes it back with a ServiceUpdate. It centralises the fetch, the single
// "no service named" error, the version and the update call that every
// mutating set*/scale*/updateService* function shares — so each caller is just
// its spec mutation. mutate may return an error to abort before the update.
func updateServiceSpec(ctx context.Context, dcli swarmapi.Client, name string, mutate func(spec *swarm.ServiceSpec) error) error {
	return updateService(ctx, dcli, name, true, mutate)
}

// updateService is updateServiceSpec with the baseline check optional. An
// editor that loaded the service earlier (Current*) passes checkBase: the
// write is refused with a *ConflictError when the service's version moved since
// that load, and otherwise carries the loaded version, so swarm's own check
// guards the remaining gap. Actions that were never preceded by an editor load
// (force update, image update) pass false and use the fresh version.
func updateService(ctx context.Context, dcli swarmapi.Client, name string, checkBase bool, mutate func(spec *swarm.ServiceSpec) error) error {
	svc, err := ServiceByName(ctx, dcli, name)
	if err != nil {
		return err
	}
	if svc == nil {
		return fmt.Errorf("no service named %q", name)
	}
	version := svc.Version
	base, based := loadedVersion(ctx, name)
	based = based && checkBase
	if based {
		if base != svc.Version.Index {
			return &ConflictError{Kind: "service", Name: name, Loaded: base, Current: svc.Version.Index}
		}
		version.Index = base
	}
	if err := refuseLegacyNetworks(ctx, dcli, svc.ID, name); err != nil {
		return err
	}
	spec := svc.Spec
	if err := mutate(&spec); err != nil {
		return err
	}
	if _, err = dcli.ServiceUpdate(ctx, svc.ID, client.ServiceUpdateOptions{Version: version, Spec: spec}); err != nil {
		if based {
			return AsConflict("service", name, err)
		}
		return err
	}
	if checkBase {
		forgetLoaded(ctx, name)
	}
	return nil
}

// loadedService is ServiceByName for an editor's read: it also records the
// version the editor's data is based on (see Baseline).
func loadedService(ctx context.Context, dcli swarmapi.Client, name string) (*swarm.Service, error) {
	svc, err := ServiceByName(ctx, dcli, name)
	if svc != nil {
		recordLoaded(ctx, name, svc.Version)
	}
	return svc, err
}

// refuseLegacyNetworks stops a read-modify-write of a service whose networks
// still sit in the top-level Spec.Networks that services created before API
// 1.44 used. The API types no longer have that field, so the spec we would
// send back lacks it — and a daemon older than Docker 25, which does not move
// it into the task template itself, would take that as "no networks" and
// detach the service. Daemons since Docker 25 never return it, so for them
// this costs one inspect and refuses nothing.
func refuseLegacyNetworks(ctx context.Context, dcli swarmapi.Client, id, name string) error {
	res, err := dcli.ServiceInspect(ctx, id, client.ServiceInspectOptions{})
	if err != nil {
		return err
	}
	if hasLegacyNetworks(res.Raw) {
		return fmt.Errorf("service %q keeps its networks in the pre-API-1.44 Spec.Networks field, which this version cannot write back without detaching them — update it once with `docker service update`, or upgrade the managers to Docker 25 or newer", name)
	}
	return nil
}

// hasLegacyNetworks reports whether a raw service inspect carries networks in
// the top-level Spec.Networks.
func hasLegacyNetworks(raw []byte) bool {
	var v struct {
		Spec struct {
			Networks []json.RawMessage
		}
	}
	return json.Unmarshal(raw, &v) == nil && len(v.Spec.Networks) > 0
}

// ScaleService sets the replica count of a replicated service.
func ScaleService(ctx context.Context, dcli swarmapi.Client, name string, replicas uint64) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.Mode.Replicated == nil {
			return fmt.Errorf("service %q is not replicated and cannot be scaled", name)
		}
		r := replicas
		spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &r}
		return nil
	})
}

// SetServicePorts replaces a service's published ports.
func SetServicePorts(ctx context.Context, dcli swarmapi.Client, name string, ports []swarm.PortConfig) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.EndpointSpec == nil {
			spec.EndpointSpec = &swarm.EndpointSpec{}
		}
		// Merge by published port + protocol: an unchanged entry keeps its
		// existing struct (name and all), only new or edited ones are replaced.
		existing := map[string]swarm.PortConfig{}
		for _, p := range spec.EndpointSpec.Ports {
			existing[portKey(p)] = p
		}
		merged := make([]swarm.PortConfig, 0, len(ports))
		for _, p := range ports {
			if e, ok := existing[portKey(p)]; ok && e.TargetPort == p.TargetPort && e.PublishMode == p.PublishMode {
				p = e
			}
			merged = append(merged, p)
		}
		spec.EndpointSpec.Ports = merged
		return nil
	})
}

func portKey(p swarm.PortConfig) string {
	return fmt.Sprintf("%d/%s", p.PublishedPort, p.Protocol)
}

// SetServiceLabels replaces a service's labels.
func SetServiceLabels(ctx context.Context, dcli swarmapi.Client, name string, labels map[string]string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		spec.Labels = labels
		return nil
	})
}

// CurrentServicePorts returns a service's published ports as editable strings.
func CurrentServicePorts(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	var out []string
	if svc.Spec.EndpointSpec != nil {
		for _, p := range svc.Spec.EndpointSpec.Ports {
			out = append(out, FormatServicePort(p))
		}
	}
	return out, nil
}

// CurrentServiceLabels returns a service's labels as editable "key=value" strings.
func CurrentServiceLabels(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	return KVPairs(svc.Spec.Labels), nil
}

// CurrentServiceReplicas returns the replica count and whether the service is
// replicated (and therefore scalable).
func CurrentServiceReplicas(ctx context.Context, dcli swarmapi.Client, name string) (replicas uint64, replicated bool, err error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return 0, false, err
	}
	if svc == nil {
		return 0, false, fmt.Errorf("no service named %q", name)
	}
	r := svc.Spec.Mode.Replicated
	if r == nil {
		return 0, false, nil
	}
	if r.Replicas != nil {
		replicas = *r.Replicas
	}
	return replicas, true, nil
}

// SetServiceNetworks replaces the networks a service is attached to. targetIDs
// are network IDs (or names the daemon can resolve). Attachments that remain
// keep their aliases and options; only new ones are created bare.
func SetServiceNetworks(ctx context.Context, dcli swarmapi.Client, name string, targetIDs []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		// Merge by Target: an attachment that stays keeps its aliases and
		// driver opts; only new networks get a bare attachment (KOR-01).
		existing := map[string]swarm.NetworkAttachmentConfig{}
		for _, n := range spec.TaskTemplate.Networks {
			existing[n.Target] = n
		}
		var nets []swarm.NetworkAttachmentConfig
		for _, id := range targetIDs {
			if n, ok := existing[id]; ok {
				nets = append(nets, n)
				continue
			}
			nets = append(nets, swarm.NetworkAttachmentConfig{Target: id})
		}
		spec.TaskTemplate.Networks = nets
		return nil
	})
}

// ListNetworkRefs returns name->ID and ID->name maps plus the sorted network
// names, for the networks editor (autocomplete + name/ID resolution).
func ListNetworkRefs(ctx context.Context, dcli swarmapi.Client) (idByName, idToName map[string]string, names []string) {
	idByName, idToName = map[string]string{}, map[string]string{}
	netsRes, err := dcli.NetworkList(ctx, client.NetworkListOptions{})
	nets := netsRes.Items
	if err != nil {
		return idByName, idToName, names
	}
	for _, n := range nets {
		idByName[n.Name] = n.ID
		idToName[n.ID] = n.Name
		names = append(names, n.Name)
	}
	sort.Strings(names)
	return idByName, idToName, names
}

// AttachedNet is one of a service's network attachments, with the network's
// resolved name and its custom aliases — for the alias editor.
type AttachedNet struct {
	Target  string
	Name    string
	Aliases []string
}

// ServiceAttachedNetworks lists a service's network attachments with their
// current aliases.
func ServiceAttachedNetworks(ctx context.Context, dcli swarmapi.Client, name string) ([]AttachedNet, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	_, idToName, _ := ListNetworkRefs(ctx, dcli)
	var out []AttachedNet
	seen := map[string]bool{}
	add := func(a swarm.NetworkAttachmentConfig) {
		if a.Target == "" || seen[a.Target] {
			return
		}
		seen[a.Target] = true
		n := idToName[a.Target]
		if n == "" {
			n = a.Target
		}
		out = append(out, AttachedNet{Target: a.Target, Name: n, Aliases: append([]string{}, a.Aliases...)})
	}
	for _, a := range svc.Spec.TaskTemplate.Networks {
		add(a)
	}
	return out, nil
}

// SetNetworkAliases replaces the aliases of a service's attachment to one
// network (read-modify-write ServiceUpdate, rolling update).
func SetNetworkAliases(ctx context.Context, dcli swarmapi.Client, name, target string, aliases []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		found := false
		for i := range spec.TaskTemplate.Networks {
			if spec.TaskTemplate.Networks[i].Target == target {
				spec.TaskTemplate.Networks[i].Aliases = aliases
				found = true
			}
		}
		if !found {
			return fmt.Errorf("service %q is not attached to network %q", name, target)
		}
		return nil
	})
}

// CurrentServiceNetworks returns the network names a service is attached to.
func CurrentServiceNetworks(ctx context.Context, dcli swarmapi.Client, name string, idToName map[string]string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	seen := map[string]bool{}
	var out []string
	add := func(target string) {
		if target == "" || seen[target] {
			return
		}
		seen[target] = true
		n := idToName[target]
		if n == "" {
			n = target
		}
		out = append(out, n)
	}
	for _, a := range svc.Spec.TaskTemplate.Networks {
		add(a.Target)
	}
	return out, nil
}

// SetServiceEnv replaces a service's environment variables ("KEY=VALUE").
// Read-modify-write ServiceUpdate (rolling update).
func SetServiceEnv(ctx context.Context, dcli swarmapi.Client, name string, env []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.ContainerSpec == nil {
			return fmt.Errorf("service %q has no container spec", name)
		}
		spec.TaskTemplate.ContainerSpec.Env = env
		return nil
	})
}

// ForceUpdateService redeploys a service without changing its spec — the
// equivalent of `docker service update --force`. Bumping TaskTemplate.ForceUpdate
// makes Swarm reconcile every task (restart/reschedule), which is how you unstick
// a service sitting in an incomplete state (e.g. 1/2 replicas). Read-modify-write
// ServiceUpdate; nothing else in the spec changes.
func ForceUpdateService(ctx context.Context, dcli swarmapi.Client, name string) error {
	return updateService(ctx, dcli, name, false, func(spec *swarm.ServiceSpec) error {
		spec.TaskTemplate.ForceUpdate++
		return nil
	})
}

// RemoveService permanently deletes a service (and stops all its tasks). This
// cannot be undone; the caller confirms first.
func RemoveService(ctx context.Context, dcli swarmapi.Client, name string) error {
	svc, err := ServiceByName(ctx, dcli, name)
	if err != nil {
		return err
	}
	if svc == nil {
		return fmt.Errorf("no service named %q", name)
	}
	_, err = dcli.ServiceRemove(ctx, svc.ID, client.ServiceRemoveOptions{})
	return err
}

// RollbackService asks the manager to roll a service back to its previous spec.
//
// This is a SERVER-side rollback (ServiceUpdateOptions.Rollback = "previous"),
// not a read-modify-write of PreviousSpec: the daemon then honours the service's
// own RollbackConfig (parallelism, delay, failure action) and reports progress
// as UpdateStatus "rollback_started", which the tree's ↺ badge already renders.
// The spec argument is required by the API but ignored when Rollback is set, so
// the current spec is passed unchanged.
func RollbackService(ctx context.Context, dcli swarmapi.Client, name string) error {
	svc, err := ServiceByName(ctx, dcli, name)
	if err != nil {
		return err
	}
	if svc == nil {
		return fmt.Errorf("no service named %q", name)
	}
	if svc.PreviousSpec == nil {
		return fmt.Errorf("service %q has no previous version to roll back to", name)
	}
	if gone, err := goneReferences(ctx, dcli, *svc.PreviousSpec); err != nil {
		return err
	} else if len(gone) > 0 {
		return fmt.Errorf("cannot roll back %q: its previous version uses %s, which no longer exist(s) — "+
			"a secret rotation or a deletion replaced it; nothing was changed. Edit the service to use the current object instead",
			name, strings.Join(gone, ", "))
	}
	_, err = dcli.ServiceUpdate(ctx, svc.ID, client.ServiceUpdateOptions{
		Version: svc.Version, Spec: svc.Spec, Rollback: "previous"})
	return err
}

// goneReferences lists the secrets and configs a spec mounts that the cluster
// no longer has ("secret \"db_rotating\""). Swarm checks only the current spec
// when an object is removed, and a rollback copies PreviousSpec without looking
// — so the rollback would start tasks that can never get their files.
func goneReferences(ctx context.Context, dcli swarmapi.Client, spec swarm.ServiceSpec) ([]string, error) {
	cs := spec.TaskTemplate.ContainerSpec
	if cs == nil {
		return nil, nil
	}
	var gone []string
	if len(cs.Secrets) > 0 {
		res, err := dcli.SecretList(ctx, client.SecretListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list secrets: %w", err)
		}
		have := idSet(res.Items, func(s swarm.Secret) string { return s.ID })
		for _, r := range cs.Secrets {
			if r != nil && !have[r.SecretID] {
				gone = append(gone, fmt.Sprintf("secret %q", r.SecretName))
			}
		}
	}
	if len(cs.Configs) > 0 {
		res, err := dcli.ConfigList(ctx, client.ConfigListOptions{})
		if err != nil {
			return nil, fmt.Errorf("list configs: %w", err)
		}
		have := idSet(res.Items, func(c swarm.Config) string { return c.ID })
		for _, r := range cs.Configs {
			if r != nil && r.ConfigID != "" && !have[r.ConfigID] {
				gone = append(gone, fmt.Sprintf("config %q", r.ConfigName))
			}
		}
	}
	return gone, nil
}

// idSet collects the IDs of items.
func idSet[T any](items []T, id func(T) string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[id(it)] = true
	}
	return m
}

// UpdateServiceImage sets a service's image (read-modify-write ServiceUpdate,
// rolling update). Used to move a :latest service onto the registry's current
// digest — the caller passes the fully-qualified ref (repo:latest@sha256:…).
func UpdateServiceImage(ctx context.Context, dcli swarmapi.Client, name, image string) error {
	return updateService(ctx, dcli, name, false, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.ContainerSpec == nil {
			return fmt.Errorf("service %q has no container spec", name)
		}
		spec.TaskTemplate.ContainerSpec.Image = image
		return nil
	})
}

// CurrentServiceEnv returns a service's environment variables as "KEY=VALUE".
func CurrentServiceEnv(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	var out []string
	if cs := svc.Spec.TaskTemplate.ContainerSpec; cs != nil {
		out = append(out, cs.Env...)
	}
	return out, nil
}

// ParseEnv splits "KEY=VALUE"; the key is trimmed and required, the value is
// kept verbatim (env values may contain '=' and meaningful whitespace).
func ParseEnv(s string) (key, value string, err error) {
	i := strings.Index(s, "=")
	if i <= 0 {
		return "", "", fmt.Errorf("environment variable must be KEY=VALUE")
	}
	key = strings.TrimSpace(s[:i])
	if key == "" {
		return "", "", fmt.Errorf("environment variable key must not be empty")
	}
	return key, s[i+1:], nil
}

// EnvFromStrings validates edited "KEY=VALUE" entries and rejects a duplicate key.
func EnvFromStrings(items []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, it := range items {
		k, v, err := ParseEnv(it)
		if err != nil {
			return nil, err
		}
		if seen[k] {
			return nil, fmt.Errorf("duplicate environment variable %q", k)
		}
		seen[k] = true
		out = append(out, k+"="+v)
	}
	return out, nil
}

// SetServiceSecrets replaces the secrets a service references. SecretNames are
// resolved to their IDs. Existing references are kept untouched; each new one is
// mounted at /run/secrets/<name>. Read-modify-write ServiceUpdate.
func SetServiceSecrets(ctx context.Context, dcli swarmapi.Client, name string, secretNames []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.ContainerSpec == nil {
			return fmt.Errorf("service %q has no container spec", name)
		}
		idByName := map[string]string{}
		if secs, e := dcli.SecretList(ctx, client.SecretListOptions{}); e == nil {
			for _, s := range secs.Items {
				idByName[s.Spec.Name] = s.ID
			}
		}
		// Merge by SecretName: a reference that stays keeps its File target
		// (name, uid, gid, mode); only new ones get the /run/secrets default.
		existing := map[string]*swarm.SecretReference{}
		for _, r := range spec.TaskTemplate.ContainerSpec.Secrets {
			existing[r.SecretName] = r
		}
		var refs []*swarm.SecretReference
		for _, sn := range secretNames {
			if r, ok := existing[sn]; ok {
				refs = append(refs, r)
				continue
			}
			id := idByName[sn]
			if id == "" {
				return fmt.Errorf("unknown secret %q", sn)
			}
			refs = append(refs, &swarm.SecretReference{
				SecretID:   id,
				SecretName: sn,
				File:       &swarm.SecretReferenceFileTarget{Name: sn, UID: "0", GID: "0", Mode: 0o444},
			})
		}
		spec.TaskTemplate.ContainerSpec.Secrets = refs
		return nil
	})
}

// CurrentServiceSecrets returns the secret names a service references.
func CurrentServiceSecrets(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	var out []string
	if cs := svc.Spec.TaskTemplate.ContainerSpec; cs != nil {
		for _, r := range cs.Secrets {
			out = append(out, r.SecretName)
		}
	}
	return out, nil
}

// SecretNames lists all secret names in the swarm, for the secrets editor's
// autocomplete. Best effort.
func SecretNames(ctx context.Context, dcli swarmapi.Client) []string {
	var out []string
	if secs, e := dcli.SecretList(ctx, client.SecretListOptions{}); e == nil {
		for _, s := range secs.Items {
			out = append(out, s.Spec.Name)
		}
	}
	sort.Strings(out)
	return out
}

// SetServiceMounts replaces a service's mounts (volumes/binds). Read-modify-
// write ServiceUpdate (rolling update).
func SetServiceMounts(ctx context.Context, dcli swarmapi.Client, name string, mounts []mount.Mount) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.ContainerSpec == nil {
			return fmt.Errorf("service %q has no container spec", name)
		}
		spec.TaskTemplate.ContainerSpec.Mounts = mergeMounts(spec.TaskTemplate.ContainerSpec.Mounts, mounts)
		return nil
	})
}

// mergeMounts keeps the existing mount (with its VolumeOptions, BindOptions,
// TmpfsOptions, ...) for every wanted mount that has the same target, type and
// source; only the read-only flag follows the wanted entry. Others are new.
func mergeMounts(existing, wanted []mount.Mount) []mount.Mount {
	byTarget := map[string]mount.Mount{}
	for _, m := range existing {
		byTarget[m.Target] = m
	}
	out := make([]mount.Mount, 0, len(wanted))
	for _, w := range wanted {
		if e, ok := byTarget[w.Target]; ok && e.Type == w.Type && e.Source == w.Source {
			e.ReadOnly = w.ReadOnly
			out = append(out, e)
			continue
		}
		out = append(out, w)
	}
	return out
}

// AddServiceMount appends a single mount to a service (read-modify-write
// ServiceUpdate). Errors if a mount already exists at the same target.
func AddServiceMount(ctx context.Context, dcli swarmapi.Client, name string, m mount.Mount) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.ContainerSpec == nil {
			return fmt.Errorf("service %q has no container spec", name)
		}
		for _, ex := range spec.TaskTemplate.ContainerSpec.Mounts {
			if ex.Target == m.Target {
				return fmt.Errorf("service %q already has a mount at %q", name, m.Target)
			}
		}
		spec.TaskTemplate.ContainerSpec.Mounts = append(spec.TaskTemplate.ContainerSpec.Mounts, m)
		return nil
	})
}

// CurrentServiceMountSpecs returns a service's mounts as editable strings.
func CurrentServiceMountSpecs(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	var out []string
	if cs := svc.Spec.TaskTemplate.ContainerSpec; cs != nil {
		for _, m := range cs.Mounts {
			out = append(out, FormatServiceMount(m))
		}
	}
	return out, nil
}

// FormatServiceMount renders a mount as "type:source:target[:ro]" (tmpfs has an
// empty source). Type-specific options are not shown; SetServiceMounts keeps
// them for mounts that stay.
func FormatServiceMount(m mount.Mount) string {
	s := fmt.Sprintf("%s:%s:%s", m.Type, m.Source, m.Target)
	if m.ReadOnly {
		s += ":ro"
	}
	return s
}

// ParseServiceMount parses "TYPE:SOURCE:TARGET[:ro]" (TYPE volume|bind) into a
// Mount. Bind sources must be absolute host paths; targets must be absolute.
func ParseServiceMount(s string) (mount.Mount, error) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	ro := false
	if len(parts) > 0 && parts[len(parts)-1] == "ro" {
		ro = true
		parts = parts[:len(parts)-1]
	}
	if len(parts) != 3 {
		return mount.Mount{}, fmt.Errorf("format: volume:NAME:TARGET[:ro] or bind:/host/path:TARGET[:ro]")
	}
	typ, src, tgt := parts[0], parts[1], parts[2]
	if tgt == "" || (src == "" && typ != "tmpfs") {
		return mount.Mount{}, fmt.Errorf("source and target are required")
	}
	if !strings.HasPrefix(tgt, "/") {
		return mount.Mount{}, fmt.Errorf("target %q must be an absolute path", tgt)
	}
	var mt mount.Type
	switch typ {
	case "volume":
		mt = mount.TypeVolume
	case "bind":
		mt = mount.TypeBind
		if !strings.HasPrefix(src, "/") {
			return mount.Mount{}, fmt.Errorf("bind source %q must be an absolute host path", src)
		}
	case "tmpfs", "npipe", "cluster":
		// Shown so existing mounts of these types survive an edit; their
		// options are preserved by SetServiceMounts.
		mt = mount.Type(typ)
	default:
		return mount.Mount{}, fmt.Errorf("mount type must be volume, bind, tmpfs, npipe or cluster (got %q)", typ)
	}
	return mount.Mount{Type: mt, Source: src, Target: tgt, ReadOnly: ro}, nil
}

// MountsFromStrings converts edited strings back to mounts, rejecting a
// duplicate target.
func MountsFromStrings(items []string) ([]mount.Mount, error) {
	var out []mount.Mount
	seen := map[string]bool{}
	for _, it := range items {
		m, err := ParseServiceMount(it)
		if err != nil {
			return nil, err
		}
		if seen[m.Target] {
			return nil, fmt.Errorf("duplicate mount target %q", m.Target)
		}
		seen[m.Target] = true
		out = append(out, m)
	}
	return out, nil
}

// CandidateNodesForService computes, client-side, the hostnames of nodes a
// service could be scheduled on (ready + active, satisfying every placement
// constraint we can evaluate). It also returns any constraints it could not
// evaluate, so the caller can qualify the result. Used for the bind-mount guard
// warning — swarmshell cannot check host paths, so it at least tells the operator
// which nodes must carry the path.
func CandidateNodesForService(ctx context.Context, dcli swarmapi.Client, name string) (nodes []string, unevaluated []string, err error) {
	svc, err := ServiceByName(ctx, dcli, name)
	if err != nil {
		return nil, nil, err
	}
	if svc == nil {
		return nil, nil, fmt.Errorf("no service named %q", name)
	}
	var constraints []string
	if p := svc.Spec.TaskTemplate.Placement; p != nil {
		constraints = p.Constraints
	}
	nlRes, err := dcli.NodeList(ctx, client.NodeListOptions{})
	nl := nlRes.Items
	if err != nil {
		return nil, nil, err
	}
	unevalSet := map[string]bool{}
	for _, n := range nl {
		if n.Status.State != swarm.NodeStateReady || n.Spec.Availability != swarm.NodeAvailabilityActive {
			continue
		}
		ok := true
		for _, c := range constraints {
			matches, known := nodeMatchesConstraint(n, c)
			if !known {
				unevalSet[c] = true
				continue
			}
			if !matches {
				ok = false
				break
			}
		}
		if ok {
			nodes = append(nodes, n.Description.Hostname)
		}
	}
	sort.Strings(nodes)
	for c := range unevalSet {
		unevaluated = append(unevaluated, c)
	}
	sort.Strings(unevaluated)
	return nodes, unevaluated, nil
}

// nodeMatchesConstraint evaluates a single Swarm placement constraint against a
// node. known is false for constraint keys it doesn't understand (caller treats
// those conservatively). Supports == and != on node.role / node.hostname /
// node.id / node.platform.os|arch / node.labels.* / engine.labels.*.
func nodeMatchesConstraint(n swarm.Node, c string) (matches, known bool) {
	c = strings.TrimSpace(c)
	var key, val string
	neg := false
	if i := strings.Index(c, "!="); i >= 0 {
		key, val, neg = strings.TrimSpace(c[:i]), strings.TrimSpace(c[i+2:]), true
	} else if i := strings.Index(c, "=="); i >= 0 {
		key, val = strings.TrimSpace(c[:i]), strings.TrimSpace(c[i+2:])
	} else {
		return false, false
	}
	var actual string
	switch {
	case key == "node.role":
		actual = string(n.Spec.Role)
	case key == "node.hostname":
		actual = n.Description.Hostname
	case key == "node.id":
		actual = n.ID
	case key == "node.platform.os":
		actual = n.Description.Platform.OS
	case key == "node.platform.arch":
		actual = n.Description.Platform.Architecture
	case strings.HasPrefix(key, "node.labels."):
		actual = n.Spec.Labels[strings.TrimPrefix(key, "node.labels.")]
	case strings.HasPrefix(key, "engine.labels."):
		actual = n.Description.Engine.Labels[strings.TrimPrefix(key, "engine.labels.")]
	default:
		return false, false
	}
	eq := actual == val
	if neg {
		return !eq, true
	}
	return eq, true
}

// CurrentServicePlacement returns the service's placement constraints (the
// `node.*` / `engine.*` == / != expressions).
func CurrentServicePlacement(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	if p := svc.Spec.TaskTemplate.Placement; p != nil {
		return append([]string{}, p.Constraints...), nil
	}
	return nil, nil
}

// SetServicePlacement replaces the service's placement constraints in one
// ServiceUpdate (read-modify-write; preferences and other placement fields are
// preserved).
func SetServicePlacement(ctx context.Context, dcli swarmapi.Client, name string, constraints []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.Placement == nil {
			spec.TaskTemplate.Placement = &swarm.Placement{}
		}
		spec.TaskTemplate.Placement.Constraints = constraints
		return nil
	})
}

// ValidatePlacementConstraint checks a single constraint and returns it in the
// canonical spaceless "key==value" / "key!=value" form. Keys are limited to the
// ones Swarm understands (and that nodeMatchesConstraint can evaluate).
func ValidatePlacementConstraint(s string) (string, error) {
	s = strings.TrimSpace(s)
	op, at := "", -1
	if i := strings.Index(s, "=="); i >= 0 {
		op, at = "==", i
	}
	if i := strings.Index(s, "!="); i >= 0 && (at < 0 || i < at) {
		op, at = "!=", i
	}
	if at < 0 {
		return "", fmt.Errorf("constraint must contain == or !=, e.g. node.labels.zone==eu")
	}
	key := strings.TrimSpace(s[:at])
	val := strings.TrimSpace(s[at+2:])
	if !knownConstraintKey(key) {
		return "", fmt.Errorf("unknown constraint key %q (use node.role / node.hostname / node.id / node.platform.os|arch / node.labels.<k> / engine.labels.<k>)", key)
	}
	if val == "" {
		return "", fmt.Errorf("constraint value must not be empty")
	}
	if strings.ContainsAny(val, " \t") {
		return "", fmt.Errorf("constraint value %q must not contain spaces", val)
	}
	return key + op + val, nil
}

// knownConstraintKey: the node attributes Swarm constrains on, and a named
// node or engine label.
func knownConstraintKey(key string) bool {
	switch key {
	case "node.role", "node.hostname", "node.id", "node.platform.os", "node.platform.arch":
		return true
	}
	for _, prefix := range []string{"node.labels.", "engine.labels."} {
		if strings.HasPrefix(key, prefix) && len(key) > len(prefix) {
			return true
		}
	}
	return false
}

// PlacementSuggestions builds fully-formed candidate constraints from the
// current cluster (node roles, hostnames, platforms and labels) for the
// placement editor's autocomplete. The operator offered is ==; the user can
// still type an != constraint by hand.
func PlacementSuggestions(ctx context.Context, dcli swarmapi.Client) ([]string, error) {
	nlRes, err := dcli.NodeList(ctx, client.NodeListOptions{})
	nl := nlRes.Items
	if err != nil {
		return nil, err
	}
	set := map[string]bool{"node.role==manager": true, "node.role==worker": true}
	for _, n := range nl {
		if h := n.Description.Hostname; h != "" {
			set["node.hostname=="+h] = true
		}
		if os := n.Description.Platform.OS; os != "" {
			set["node.platform.os=="+os] = true
		}
		if a := n.Description.Platform.Architecture; a != "" {
			set["node.platform.arch=="+a] = true
		}
		for k, v := range n.Spec.Labels {
			set["node.labels."+k+"=="+v] = true
		}
		for k, v := range n.Description.Engine.Labels {
			set["engine.labels."+k+"=="+v] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// CurrentServiceSpread returns the descriptors of the service's spread
// placement preferences (Placement.Preferences[].Spread.SpreadDescriptor).
func CurrentServiceSpread(ctx context.Context, dcli swarmapi.Client, name string) ([]string, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, fmt.Errorf("no service named %q", name)
	}
	var out []string
	if p := svc.Spec.TaskTemplate.Placement; p != nil {
		for _, pref := range p.Preferences {
			if pref.Spread != nil {
				out = append(out, pref.Spread.SpreadDescriptor)
			}
		}
	}
	return out, nil
}

// SetServiceSpread replaces the service's spread placement preferences (in the
// given order) in one ServiceUpdate. Constraints and other placement fields are
// preserved.
func SetServiceSpread(ctx context.Context, dcli swarmapi.Client, name string, descriptors []string) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.Placement == nil {
			spec.TaskTemplate.Placement = &swarm.Placement{}
		}
		prefs := make([]swarm.PlacementPreference, 0, len(descriptors))
		for _, d := range descriptors {
			prefs = append(prefs, swarm.PlacementPreference{Spread: &swarm.SpreadOver{SpreadDescriptor: d}})
		}
		spec.TaskTemplate.Placement.Preferences = prefs
		return nil
	})
}

// ValidateSpreadDescriptor checks a spread descriptor — a bare node attribute
// (no operator/value) that Swarm spreads tasks evenly over.
func ValidateSpreadDescriptor(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("spread descriptor must not be empty, e.g. node.labels.zone")
	}
	if strings.ContainsAny(s, " \t=!") {
		return "", fmt.Errorf("spread descriptor %q is just a node attribute — no operator or value", s)
	}
	known := s == "node.hostname" || s == "node.id" || s == "node.role" ||
		s == "node.platform.os" || s == "node.platform.arch" ||
		(strings.HasPrefix(s, "node.labels.") && len(s) > len("node.labels.")) ||
		(strings.HasPrefix(s, "engine.labels.") && len(s) > len("engine.labels."))
	if !known {
		return "", fmt.Errorf("unknown spread descriptor %q (use node.hostname / node.id / node.role / node.platform.os|arch / node.labels.<k> / engine.labels.<k>)", s)
	}
	return s, nil
}

// SpreadSuggestions builds candidate spread descriptors (bare node attributes)
// from the current cluster for the spread editor's autocomplete.
func SpreadSuggestions(ctx context.Context, dcli swarmapi.Client) ([]string, error) {
	nlRes, err := dcli.NodeList(ctx, client.NodeListOptions{})
	nl := nlRes.Items
	if err != nil {
		return nil, err
	}
	set := map[string]bool{
		"node.hostname": true, "node.role": true,
		"node.platform.os": true, "node.platform.arch": true,
	}
	for _, n := range nl {
		for k := range n.Spec.Labels {
			set["node.labels."+k] = true
		}
		for k := range n.Description.Engine.Labels {
			set["engine.labels."+k] = true
		}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// ServiceResources holds a service's CPU/memory limits and reservations as
// display strings (empty = unset). CPU is in cores (e.g. "0.5"); memory is a
// human size (e.g. "512MiB").
type ServiceResources struct {
	CPULimit, MemLimit, CPUReservation, MemReservation string
}

// CurrentServiceResources returns the service's current limits/reservations as
// display strings for the resources editor.
func CurrentServiceResources(ctx context.Context, dcli swarmapi.Client, name string) (ServiceResources, error) {
	svc, err := loadedService(ctx, dcli, name)
	if err != nil {
		return ServiceResources{}, err
	}
	if svc == nil {
		return ServiceResources{}, fmt.Errorf("no service named %q", name)
	}
	var r ServiceResources
	if res := svc.Spec.TaskTemplate.Resources; res != nil {
		if l := res.Limits; l != nil {
			r.CPULimit = FormatCPUCores(l.NanoCPUs)
			r.MemLimit = FormatMemBytes(l.MemoryBytes)
		}
		if rv := res.Reservations; rv != nil {
			r.CPUReservation = FormatCPUCores(rv.NanoCPUs)
			r.MemReservation = FormatMemBytes(rv.MemoryBytes)
		}
	}
	return r, nil
}

// SetServiceResources sets the service's CPU/memory limits and reservations in
// one ServiceUpdate. A zero value clears that field (Swarm treats 0 as
// unlimited). Pids limits and generic (device) reservations are preserved.
func SetServiceResources(ctx context.Context, dcli swarmapi.Client, name string, cpuLimit, memLimit, cpuReservation, memReservation int64) error {
	return updateServiceSpec(ctx, dcli, name, func(spec *swarm.ServiceSpec) error {
		if spec.TaskTemplate.Resources == nil {
			spec.TaskTemplate.Resources = &swarm.ResourceRequirements{}
		}
		res := spec.TaskTemplate.Resources
		if res.Limits == nil {
			res.Limits = &swarm.Limit{}
		}
		res.Limits.NanoCPUs = cpuLimit
		res.Limits.MemoryBytes = memLimit
		if res.Reservations == nil {
			res.Reservations = &swarm.Resources{}
		}
		res.Reservations.NanoCPUs = cpuReservation
		res.Reservations.MemoryBytes = memReservation
		return nil
	})
}

// maxCores is the most cores whose NanoCPUs still fit an int64.
const maxCores = math.MaxInt64 / 1e9

// ParseCPUCores parses a CPU amount in cores ("0.5", "2") into NanoCPUs. An
// Empty string means "unset" (0).
func ParseCPUCores(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	cores, err := strconv.ParseFloat(s, 64)
	// NaN and +-Inf parse without error, and a float beyond int64 converts to
	// the minimum value: both would reach the manager as a nonsense limit.
	if err != nil || cores < 0 || math.IsNaN(cores) || cores >= maxCores {
		return 0, fmt.Errorf("invalid CPU value %q (use cores, e.g. 0.5 or 2)", s)
	}
	return int64(cores * 1e9), nil
}

// ParseMemBytes parses a human memory size ("512m", "2g", "1.5GiB") into bytes.
// An empty string means "unset" (0).
func ParseMemBytes(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	b, err := units.RAMInBytes(s)
	if err != nil || b < 0 {
		return 0, fmt.Errorf("invalid memory value %q (use e.g. 512m, 2g, 1.5GiB)", s)
	}
	return b, nil
}

// FormatCPUCores renders NanoCPUs as a compact cores string ("" when unset).
func FormatCPUCores(nano int64) string {
	if nano <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(nano)/1e9, 'f', -1, 64)
}

// FormatMemBytes renders bytes as a 1024-based size ("" when unset).
func FormatMemBytes(b int64) string {
	if b <= 0 {
		return ""
	}
	return units.BytesSize(float64(b))
}

// FormatServicePort renders a port config as "published:target/proto", with a
// " host" suffix for host-mode ports (ingress is the unmarked default).
func FormatServicePort(p swarm.PortConfig) string {
	s := fmt.Sprintf("%d:%d/%s", p.PublishedPort, p.TargetPort, p.Protocol)
	if p.PublishMode == swarm.PortConfigPublishModeHost {
		s += " host"
	}
	return s
}

// ParseServicePort parses "PUBLISHED:TARGET[/proto][ host]" (proto tcp|udp|sctp,
// default tcp) into a PortConfig; ingress mode unless " host" is appended.
func ParseServicePort(s string) (swarm.PortConfig, error) {
	s = strings.TrimSpace(s)
	mode := swarm.PortConfigPublishModeIngress
	if f := strings.Fields(s); len(f) == 2 && f[1] == "host" {
		mode = swarm.PortConfigPublishModeHost
		s = f[0]
	} else if len(f) == 2 && f[1] == "ingress" {
		s = f[0]
	}
	proto := "tcp"
	if i := strings.LastIndex(s, "/"); i >= 0 {
		proto = strings.ToLower(strings.TrimSpace(s[i+1:]))
		s = s[:i]
	}
	pt := strings.SplitN(s, ":", 2)
	if len(pt) != 2 {
		return swarm.PortConfig{}, fmt.Errorf("port must be PUBLISHED:TARGET[/proto], e.g. 8080:80/tcp")
	}
	pub, err := strconv.ParseUint(strings.TrimSpace(pt[0]), 10, 16)
	if err != nil || pub == 0 {
		return swarm.PortConfig{}, fmt.Errorf("invalid published port %q", pt[0])
	}
	tgt, err := strconv.ParseUint(strings.TrimSpace(pt[1]), 10, 16)
	if err != nil || tgt == 0 {
		return swarm.PortConfig{}, fmt.Errorf("invalid target port %q", pt[1])
	}
	switch proto {
	case "tcp", "udp", "sctp":
	default:
		return swarm.PortConfig{}, fmt.Errorf("protocol must be tcp, udp or sctp (got %q)", proto)
	}
	return swarm.PortConfig{
		Protocol:      network.IPProtocol(proto),
		PublishedPort: uint32(pub),
		TargetPort:    uint32(tgt),
		PublishMode:   mode,
	}, nil
}

// PortsFromStrings converts edited strings back to port configs, rejecting a
// duplicate published-port/protocol pair.
func PortsFromStrings(items []string) ([]swarm.PortConfig, error) {
	var out []swarm.PortConfig
	seen := map[string]bool{}
	for _, it := range items {
		p, err := ParseServicePort(it)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%d/%s", p.PublishedPort, p.Protocol)
		if seen[key] {
			return nil, fmt.Errorf("duplicate published port %s", key)
		}
		seen[key] = true
		out = append(out, p)
	}
	return out, nil
}

// ParseLabel splits "key=value" (value may be empty; key may not).
func ParseLabel(s string) (string, string, error) {
	i := strings.Index(s, "=")
	if i <= 0 {
		return "", "", fmt.Errorf("label must be key=value")
	}
	k := strings.TrimSpace(s[:i])
	if k == "" {
		return "", "", fmt.Errorf("label key must not be empty")
	}
	return k, strings.TrimSpace(s[i+1:]), nil
}

// LabelsFromStrings converts edited "key=value" strings back to a label map,
// rejecting a duplicate key.
func LabelsFromStrings(items []string) (map[string]string, error) {
	out := map[string]string{}
	for _, it := range items {
		k, v, err := ParseLabel(it)
		if err != nil {
			return nil, err
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("duplicate label key %q", k)
		}
		out[k] = v
	}
	return out, nil
}

// ParseKVList parses a comma-separated "k=v,k=v" string into a map, tolerating
// surrounding spaces and empty segments. Empty input yields a nil map.
func ParseKVList(s string) (map[string]string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	var items []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			items = append(items, p)
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	return LabelsFromStrings(items)
}
