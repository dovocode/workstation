package compiler

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/runtime/netbird"
	"github.com/dovocode/workstation/internal/runtime/tailscale"
)

func (c *compiler) evalNetBird(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2160", fmt.Sprintf("invalid netbird name %q", name), "")
	}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2160", fmt.Sprintf("unexpected nested block %q in netbird", blk.Name), "")
	}

	payload := netbird.Payload{
		Name:    name,
		Install: true,
		Service: true,
	}
	var dependsOn []string

	for _, f := range s.Fields {
		switch f.Key {
		case "binary":
			payload.Binary, _ = c.evalString(f.Value, sc, "binary")
		case "install":
			payload.Install, _ = c.evalBool(f.Value, sc, "install")
		case "service":
			payload.Service, _ = c.evalBool(f.Value, sc, "service")
		case "profile":
			payload.Profile, _ = c.evalString(f.Value, sc, "profile")
		case "management_url":
			if v, ok := c.evalString(f.Value, sc, "management_url"); ok {
				if !strings.HasPrefix(v, "https://") && !strings.HasPrefix(v, "http://") {
					c.bag.Add(f.Value.GetSpan(), "E2160", fmt.Sprintf("netbird management_url %q must start with https:// or http://", v), "")
				}
				payload.ManagementURL = v
			}
		case "hostname":
			payload.Hostname, _ = c.evalString(f.Value, sc, "hostname")
		case "setup_key":
			payload.SetupKey, _ = c.evalString(f.Value, sc, "setup_key")
		case "allow_server_ssh":
			if b, ok := c.evalBool(f.Value, sc, "allow_server_ssh"); ok {
				payload.AllowServerSSH = &b
			}
		case "allow_server_vnc":
			if b, ok := c.evalBool(f.Value, sc, "allow_server_vnc"); ok {
				payload.AllowServerVNC = &b
			}
		case "disable_dns":
			if b, ok := c.evalBool(f.Value, sc, "disable_dns"); ok {
				payload.DisableDNS = &b
			}
		case "disable_client_routes":
			if b, ok := c.evalBool(f.Value, sc, "disable_client_routes"); ok {
				payload.DisableClientRoutes = &b
			}
		case "disable_server_routes":
			if b, ok := c.evalBool(f.Value, sc, "disable_server_routes"); ok {
				payload.DisableServerRoutes = &b
			}
		case "block_inbound":
			if b, ok := c.evalBool(f.Value, sc, "block_inbound"); ok {
				payload.BlockInbound = &b
			}
		case "block_lan_access":
			if b, ok := c.evalBool(f.Value, sc, "block_lan_access"); ok {
				payload.BlockLANAccess = &b
			}
		case "enable_local_metrics":
			if b, ok := c.evalBool(f.Value, sc, "enable_local_metrics"); ok {
				payload.EnableLocalMetrics = &b
			}
		case "local_metrics_address":
			payload.LocalMetricsAddress, _ = c.evalString(f.Value, sc, "local_metrics_address")
		case "no_browser":
			if b, ok := c.evalBool(f.Value, sc, "no_browser"); ok {
				payload.NoBrowser = &b
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2160", fmt.Sprintf("unknown field %q in netbird", f.Key), "")
		}
	}

	payloadJSON, _ := json.Marshal(payload)
	mkCmd := func(action string) ir.CommandSpec {
		return ir.CommandSpec{
			Command: "workstation",
			Args:    []string{"_runtime", "netbird", string(payloadJSON), action},
		}
	}

	for _, action := range []string{"status", "up", "down", "networks", "setup"} {
		cmd := mkCmd(action)
		c.addTask(name+":"+action, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("netbird %s: %s", name, action),
		}, s.Override, s.Span, sc)
	}

	checkCmd := mkCmd("check")
	setupCmd := mkCmd("setup")
	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      "netbird-" + name,
		DependsOn: dependsOn,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{setupCmd},
		},
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalTailscale(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2161", fmt.Sprintf("invalid tailscale name %q", name), "")
	}

	payload := tailscale.Payload{
		Name:    name,
		Install: true,
	}
	var dependsOn []string

	for _, f := range s.Fields {
		switch f.Key {
		case "binary":
			payload.Binary, _ = c.evalString(f.Value, sc, "binary")
		case "install":
			payload.Install, _ = c.evalBool(f.Value, sc, "install")
		case "hostname":
			payload.Hostname, _ = c.evalString(f.Value, sc, "hostname")
		case "auth_key":
			payload.AuthKey, _ = c.evalString(f.Value, sc, "auth_key")
		case "accept_routes":
			if b, ok := c.evalBool(f.Value, sc, "accept_routes"); ok {
				payload.AcceptRoutes = &b
			}
		case "accept_dns":
			if b, ok := c.evalBool(f.Value, sc, "accept_dns"); ok {
				payload.AcceptDNS = &b
			}
		case "ssh":
			if b, ok := c.evalBool(f.Value, sc, "ssh"); ok {
				payload.SSH = &b
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2161", fmt.Sprintf("unknown field %q in tailscale", f.Key), "")
		}
	}

	seenRoutes := map[string]bool{}
	for _, blk := range s.Blocks {
		if blk.Name != "serve" {
			c.bag.Add(blk.Span, "E2161", fmt.Sprintf("unknown nested block %q in tailscale", blk.Name), `expected 'serve "<name>" { ... }'`)
			continue
		}
		rName := strings.TrimSpace(blk.Label)
		if rName == "" {
			c.bag.Add(blk.Span, "E2161", `tailscale serve block requires a name, e.g. serve "llm" { ... }`, "")
			continue
		}
		if seenRoutes[rName] {
			c.bag.Add(blk.Span, "E2161", fmt.Sprintf("duplicate serve route %q in tailscale %q", rName, name), "")
			continue
		}
		seenRoutes[rName] = true
		route := tailscale.ServeRoute{
			Name:      rName,
			HTTPSPort: 443,
		}
		for _, f := range blk.Fields {
			switch f.Key {
			case "https_port":
				if v, ok := c.evalInt(f.Value, sc, "https_port"); ok {
					if v < 1 || v > 65535 {
						c.bag.Add(f.Value.GetSpan(), "E2161", "https_port must be between 1 and 65535", "")
					}
					route.HTTPSPort = int(v)
				}
			case "path":
				route.Path, _ = c.evalString(f.Value, sc, "path")
			case "target":
				route.Target, _ = c.evalString(f.Value, sc, "target")
			case "funnel":
				route.Funnel, _ = c.evalBool(f.Value, sc, "funnel")
			case "depends_on":
				dependsOn = append(dependsOn, c.evalDependsOn(f.Value, sc)...)
			default:
				c.bag.Add(f.KeySpan, "E2161", fmt.Sprintf("unknown field %q in tailscale serve %q", f.Key, rName), "")
			}
		}
		if strings.TrimSpace(route.Target) == "" {
			c.bag.Add(blk.Span, "E2161", fmt.Sprintf("tailscale serve %q requires 'target'", rName), "")
			continue
		}
		payload.Routes = append(payload.Routes, route)
	}

	payloadJSON, _ := json.Marshal(payload)
	mkCmd := func(action string) ir.CommandSpec {
		return ir.CommandSpec{
			Command: "workstation",
			Args:    []string{"_runtime", "tailscale", string(payloadJSON), action},
		}
	}

	for _, action := range []string{"status", "up", "down", "serve", "setup"} {
		cmd := mkCmd(action)
		c.addTask(name+":"+action, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("tailscale %s: %s", name, action),
		}, s.Override, s.Span, sc)
	}

	checkCmd := mkCmd("check")
	setupCmd := mkCmd("setup")
	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      "tailscale-" + name,
		DependsOn: dedupeStrings(dependsOn),
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{setupCmd},
		},
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}
