package compiler

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/dsl/diag"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/remote"
	"github.com/dovocode/workstation/internal/runtime/cua"
	"github.com/dovocode/workstation/internal/runtime/firecracker"
	"github.com/dovocode/workstation/internal/runtime/lima"
	"github.com/dovocode/workstation/internal/runtime/microsandbox"
	"github.com/dovocode/workstation/internal/runtime/mobile"
	"github.com/dovocode/workstation/internal/runtime/npmhealth"
)

// --- Builtin function calls (sh.*, docker.*, sbx.*, cua.*, microsandbox.*) ---

func (c *compiler) evalCall(call *ast.CallExpr, sc *evalScope) Value {
	callee := c.evalExpr(call.Callee, sc)
	if callee.Kind == ValInvalid {
		return invalidVal()
	}
	if callee.Kind != ValBuiltinFn {
		c.bag.Add(call.Span, "E2100", fmt.Sprintf("cannot call value of type %s", callee.Kind), "")
		return invalidVal()
	}
	switch {
	case strings.HasPrefix(callee.FnName, "sh."):
		return c.evalShellCall(callee.FnName, call, sc)
	case strings.HasPrefix(callee.FnName, "secret."):
		return c.evalSecretCall(callee.FnName, call, sc)
	case strings.HasPrefix(callee.FnName, "docker."):
		return c.evalDockerCall(callee.FnName, call, sc)
	case strings.HasPrefix(callee.FnName, "sbx."):
		return c.evalSbxCall(callee.FnName, call, sc)
	case strings.HasPrefix(callee.FnName, "microsandbox."):
		return c.evalMicrosandboxTaskCall(callee.FnName, call, sc)
	case strings.HasPrefix(callee.FnName, "cua."):
		return c.evalCuaCall(callee.FnName, call, sc)
	case callee.FnName == "read_json" || callee.FnName == "read_toml":
		return c.evalReadDataCall(callee.FnName, call, sc)
	default:
		c.bag.Add(call.Span, "E2100", fmt.Sprintf("unknown builtin function %q", callee.FnName), "")
		return invalidVal()
	}
}

func (c *compiler) evalReadDataCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	if len(call.Args) != 1 || len(call.Named) > 0 {
		c.bag.Add(call.Span, "E2102", fmt.Sprintf("%s() takes 1 relative path string argument", fn), "")
		return invalidVal()
	}
	rel, ok := c.evalString(call.Args[0], sc, "path")
	if !ok {
		return invalidVal()
	}
	if strings.TrimSpace(rel) == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "~") {
		c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("%s() requires a config-relative path, got %q", fn, rel), "")
		return invalidVal()
	}
	if remote.IsRemote(sc.filePath) {
		c.bag.Add(call.Span, "E2102", fmt.Sprintf("%s() is not permitted inside remote .ws files", fn), "")
		return invalidVal()
	}
	root := filepath.Clean(c.ctx.ConfigDir)
	full := filepath.Clean(filepath.Join(root, rel))
	within, err := filepath.Rel(root, full)
	if err != nil || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) {
		c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("%s() path %q escapes config_dir", fn, rel), "")
		return invalidVal()
	}
	raw, err := c.opts.ReadFile(full)
	if err != nil {
		c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("%s(%q): %v", fn, rel, err), "")
		return invalidVal()
	}
	var parsed any
	if fn == "read_json" {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("read_json(%q): %v", rel, err), "")
			return invalidVal()
		}
	} else {
		var doc map[string]any
		if _, err := toml.Decode(string(raw), &doc); err != nil {
			c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("read_toml(%q): %v", rel, err), "")
			return invalidVal()
		}
		parsed = doc
	}
	v, err := FromConfigValue(parsed)
	if err != nil {
		c.bag.Add(call.Args[0].GetSpan(), "E2102", fmt.Sprintf("%s(%q): %v", fn, rel, err), "")
		return invalidVal()
	}
	return v
}

func (c *compiler) evalShellCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	switch fn {
	case "sh.var":
		if len(call.Args) != 1 || len(call.Named) > 0 {
			c.bag.Add(call.Span, "E2101", "sh.var() takes 1 string argument", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "variable name")
		if !ok {
			return invalidVal()
		}
		if !ir.ValidateShellVar(name) {
			c.bag.Add(call.Args[0].GetSpan(), "E2101", fmt.Sprintf("invalid shell variable %q", name), "")
			return invalidVal()
		}
		return Value{Kind: ValShellExpr, ShellVal: &ir.ShellValue{Kind: ir.ShellValVariable, Name: name}}

	case "sh.home":
		if len(call.Args) > 1 || len(call.Named) > 0 {
			c.bag.Add(call.Span, "E2101", "sh.home() takes 0 or 1 string argument", "")
			return invalidVal()
		}
		rel := ""
		if len(call.Args) == 1 {
			var ok bool
			rel, ok = c.evalString(call.Args[0], sc, "path")
			if !ok {
				return invalidVal()
			}
			if strings.ContainsAny(rel, "\x00\n") {
				c.bag.Add(call.Args[0].GetSpan(), "E2101", "invalid home-relative path in sh.home()", "")
				return invalidVal()
			}
		}
		return Value{Kind: ValShellExpr, ShellVal: &ir.ShellValue{Kind: ir.ShellValHome, Path: strings.TrimPrefix(rel, "/")}}

	case "sh.concat":
		if len(call.Args) == 0 || len(call.Named) > 0 {
			c.bag.Add(call.Span, "E2101", "sh.concat() requires at least 1 argument", "")
			return invalidVal()
		}
		vals := make([]ir.ShellValue, 0, len(call.Args))
		for _, a := range call.Args {
			sv, ok := c.evalShellValue(a, sc)
			if !ok {
				return invalidVal()
			}
			vals = append(vals, sv)
		}
		return Value{Kind: ValShellExpr, ShellVal: &ir.ShellValue{Kind: ir.ShellValConcat, Values: vals}}

	case "sh.capture":
		if len(call.Args) < 1 || len(call.Args) > 2 {
			c.bag.Add(call.Span, "E2101", "sh.capture(command, [args], stderr = ...) expects 1 or 2 positional arguments", "")
			return invalidVal()
		}
		cmd, ok := c.evalString(call.Args[0], sc, "command")
		if !ok || cmd == "" || strings.ContainsAny(cmd, "\x00\n") {
			c.bag.Add(call.Args[0].GetSpan(), "E2101", "invalid command in sh.capture()", "")
			return invalidVal()
		}
		var args []ir.ShellValue
		if len(call.Args) == 2 {
			args, ok = c.evalShellValueList(call.Args[1], sc)
			if !ok {
				return invalidVal()
			}
		}
		stderrMode := ""
		for _, f := range call.Named {
			if f.Key == "stderr" {
				if v, ok := c.evalEnum(f.Value, sc, []string{"inherit", "ignore"}); ok {
					stderrMode = v
				}
			} else {
				c.bag.Add(f.KeySpan, "E2101", fmt.Sprintf("unknown sh.capture option %q", f.Key), "")
			}
		}
		return Value{
			Kind: ValShellExpr,
			ShellVal: &ir.ShellValue{
				Kind:    ir.ShellValCapture,
				Command: &ir.ShellCommand{Command: cmd, Args: args, Stderr: stderrMode},
			},
		}
	default:
		c.bag.Add(call.Span, "E2101", fmt.Sprintf("unknown shell helper %q", fn), "")
		return invalidVal()
	}
}

func (c *compiler) parseHostTaskNamed(named []ast.Field, sc *evalScope, extra map[string]ast.Field) ir.TaskDefinition {
	var def ir.TaskDefinition
	for _, f := range named {
		switch f.Key {
		case "description":
			if v, ok := c.evalString(f.Value, sc, "description"); ok {
				def.Description = v
			}
		case "cwd":
			if v, ok := c.evalString(f.Value, sc, "cwd"); ok {
				def.Cwd = v
			}
		case "env", "environment":
			if v, ok := c.evalStringMap(f.Value, sc, f.Key); ok {
				def.Environment = v
			}
		default:
			if extra != nil {
				extra[f.Key] = f
			} else {
				c.bag.Add(f.KeySpan, "E2102", fmt.Sprintf("unknown option %q", f.Key), "")
			}
		}
	}
	return def
}

func (c *compiler) nestedWorkstationArgs(opts map[string]ast.Field, span diag.Span, sc *evalScope) ([]string, bool) {
	executable := "workstation"
	var config, machine string
	var planMode, frozen, noRemove bool
	for k, f := range opts {
		switch k {
		case "config":
			if v, ok := c.evalString(f.Value, sc, "config"); ok {
				config = v
			}
		case "executable":
			if v, ok := c.evalString(f.Value, sc, "executable"); ok {
				executable = v
			}
		case "machine":
			if v, ok := c.evalString(f.Value, sc, "machine"); ok {
				machine = v
			}
		case "plan":
			if b, ok := c.evalBool(f.Value, sc, "plan"); ok {
				planMode = b
			}
		case "frozen":
			if b, ok := c.evalBool(f.Value, sc, "frozen"); ok {
				frozen = b
			}
		case "no_remove":
			if b, ok := c.evalBool(f.Value, sc, "no_remove"); ok {
				noRemove = b
			}
		default:
			c.bag.Add(f.KeySpan, "E2103", fmt.Sprintf("unknown nested workstation option %q", k), "")
		}
	}
	if !ir.ValidPositional(executable) || !ir.ValidPositional(config) {
		c.bag.Add(span, "E2103", "nested workstation requires a valid guest 'config' path", "")
		return nil, false
	}
	sub := "build"
	if planMode {
		sub = "plan"
	}
	args := []string{executable, sub, "--config", config}
	if machine != "" {
		if !ir.ValidPositional(machine) {
			c.bag.Add(span, "E2103", "invalid guest machine name", "")
			return nil, false
		}
		args = append(args, "--machine", machine)
	}
	if frozen {
		args = append(args, "--frozen-lockfile")
	}
	if noRemove {
		args = append(args, "--no-remove")
	}
	return args, true
}

func (c *compiler) evalDockerCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	switch fn {
	case "docker.run":
		if len(call.Args) < 2 || len(call.Args) > 3 {
			c.bag.Add(call.Span, "E2104", "docker.run(name, image, [command], ...) takes 2 or 3 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		image, ok2 := c.evalString(call.Args[1], sc, "image")
		if !ok1 || !ok2 {
			return invalidVal()
		}
		if !ir.ValidInstanceName(name) || !ir.ValidPositional(image) {
			c.bag.Add(call.Span, "E2104", "invalid docker container name or image", "")
			return invalidVal()
		}
		var cmd []string
		if len(call.Args) == 3 {
			var ok bool
			cmd, ok = c.evalStringList(call.Args[2], sc, "command")
			if !ok {
				return invalidVal()
			}
		}
		extra := map[string]ast.Field{}
		def := c.parseHostTaskNamed(call.Named, sc, extra)
		args := []string{"run", "--name", name}
		for k, f := range extra {
			switch k {
			case "detach":
				if b, ok := c.evalBool(f.Value, sc, "detach"); ok && b {
					args = append(args, "--detach")
				}
			case "remove_on_exit":
				if b, ok := c.evalBool(f.Value, sc, "remove_on_exit"); ok && b {
					args = append(args, "--rm")
				}
			case "env_files":
				if files, ok := c.evalStringList(f.Value, sc, "env_files"); ok {
					for _, ef := range files {
						if !ir.ValidPositional(ef) {
							c.bag.Add(f.Value.GetSpan(), "E2104", fmt.Sprintf("invalid env_file %q", ef), "")
						}
						args = append(args, "--env-file", ef)
					}
				}
			default:
				c.bag.Add(f.KeySpan, "E2104", fmt.Sprintf("unknown docker.run option %q", k), "")
			}
		}
		args = append(args, image)
		args = append(args, cmd...)
		def.Command = "docker"
		def.Args = args
		return taskVal(def)

	case "docker.exec":
		if len(call.Args) != 2 {
			c.bag.Add(call.Span, "E2104", "docker.exec(name, command) takes 2 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		cmd, ok2 := c.evalStringList(call.Args[1], sc, "command")
		if !ok1 || !ok2 || !ir.ValidInstanceName(name) || len(cmd) == 0 {
			c.bag.Add(call.Span, "E2104", "docker.exec requires a valid container name and non-empty command list", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "docker"
		def.Args = append([]string{"exec", name}, cmd...)
		return taskVal(def)

	case "docker.stop", "docker.remove":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2104", fn+"(name) takes 1 positional argument", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2104", "invalid docker container name", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		sub := "stop"
		if fn == "docker.remove" {
			sub = "rm"
		}
		def.Command = "docker"
		def.Args = []string{sub, name}
		return taskVal(def)

	case "docker.compose":
		if len(call.Args) != 3 {
			c.bag.Add(call.Span, "E2104", "docker.compose(project, file, operation) takes 3 positional arguments", "")
			return invalidVal()
		}
		project, ok1 := c.evalString(call.Args[0], sc, "project")
		file, ok2 := c.evalString(call.Args[1], sc, "file")
		op, ok3 := c.evalEnum(call.Args[2], sc, []string{"up", "down", "ps", "logs", "pull"})
		if !ok1 || !ok2 || !ok3 {
			return invalidVal()
		}
		if !ir.ValidComposeProject(project) || !ir.ValidPositional(file) {
			c.bag.Add(call.Span, "E2104", "invalid Compose project name or file", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		args := []string{"compose", "--project-name", project, "--file", file, op}
		if op == "up" {
			args = append(args, "--detach")
		}
		def.Command = "docker"
		def.Args = args
		return taskVal(def)

	case "docker.workstation":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2104", "docker.workstation(name, config = ...) takes 1 positional argument plus guest options", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2104", "invalid container name", "")
			return invalidVal()
		}
		extra := map[string]ast.Field{}
		def := c.parseHostTaskNamed(call.Named, sc, extra)
		nested, ok := c.nestedWorkstationArgs(extra, call.Span, sc)
		if !ok {
			return invalidVal()
		}
		def.Command = "docker"
		def.Args = append([]string{"exec", name}, nested...)
		return taskVal(def)

	default:
		c.bag.Add(call.Span, "E2104", fmt.Sprintf("unknown docker helper %q", fn), "valid helpers: docker.run, docker.exec, docker.stop, docker.remove, docker.compose, docker.workstation")
		return invalidVal()
	}
}

func (c *compiler) evalSbxCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	switch fn {
	case "sbx.create":
		if len(call.Args) != 3 {
			c.bag.Add(call.Span, "E2105", "sbx.create(name, agent, workspace) takes 3 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		agent, ok2 := c.evalString(call.Args[1], sc, "agent")
		ws, ok3 := c.evalString(call.Args[2], sc, "workspace")
		if !ok1 || !ok2 || !ok3 || !ir.ValidInstanceName(name) || !ir.ValidPositional(agent) || !ir.ValidPositional(ws) {
			c.bag.Add(call.Span, "E2105", "invalid sbx.create arguments", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "sbx"
		def.Args = []string{"create", "--name", name, agent, ws}
		return taskVal(def)

	case "sbx.exec":
		if len(call.Args) != 2 {
			c.bag.Add(call.Span, "E2105", "sbx.exec(name, command) takes 2 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		cmd, ok2 := c.evalStringList(call.Args[1], sc, "command")
		if !ok1 || !ok2 || !ir.ValidInstanceName(name) || len(cmd) == 0 {
			c.bag.Add(call.Span, "E2105", "invalid sbx.exec arguments", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "sbx"
		def.Args = append([]string{"exec", name}, cmd...)
		return taskVal(def)

	case "sbx.stop", "sbx.remove":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2105", fn+"(name) takes 1 positional argument", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2105", "invalid sandbox name", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		sub := "stop"
		if fn == "sbx.remove" {
			sub = "rm"
		}
		def.Command = "sbx"
		def.Args = []string{sub, name}
		return taskVal(def)

	case "sbx.workstation":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2105", "sbx.workstation(name, config = ...) takes 1 positional argument plus guest options", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2105", "invalid sandbox name", "")
			return invalidVal()
		}
		extra := map[string]ast.Field{}
		def := c.parseHostTaskNamed(call.Named, sc, extra)
		nested, ok := c.nestedWorkstationArgs(extra, call.Span, sc)
		if !ok {
			return invalidVal()
		}
		def.Command = "sbx"
		def.Args = append([]string{"exec", name}, nested...)
		return taskVal(def)

	default:
		c.bag.Add(call.Span, "E2105", fmt.Sprintf("unknown sbx helper %q", fn), "")
		return invalidVal()
	}
}

func (c *compiler) evalMicrosandboxTaskCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	switch fn {
	case "microsandbox.create":
		if len(call.Args) != 2 {
			c.bag.Add(call.Span, "E2106", "microsandbox.create(name, image) takes 2 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		image, ok2 := c.evalString(call.Args[1], sc, "image")
		if !ok1 || !ok2 || !ir.ValidInstanceName(name) || !ir.ValidPositional(image) {
			c.bag.Add(call.Span, "E2106", "invalid microsandbox.create arguments", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "msb"
		def.Args = []string{"create", "--name", name, image}
		return taskVal(def)

	case "microsandbox.exec":
		if len(call.Args) != 2 {
			c.bag.Add(call.Span, "E2106", "microsandbox.exec(name, command) takes 2 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		cmd, ok2 := c.evalStringList(call.Args[1], sc, "command")
		if !ok1 || !ok2 || !ir.ValidInstanceName(name) || len(cmd) == 0 {
			c.bag.Add(call.Span, "E2106", "invalid microsandbox.exec arguments", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "msb"
		def.Args = append([]string{"exec", name, "--"}, cmd...)
		return taskVal(def)

	case "microsandbox.remove":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2106", "microsandbox.remove(name) takes 1 positional argument", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2106", "invalid microsandbox name", "")
			return invalidVal()
		}
		def := c.parseHostTaskNamed(call.Named, sc, nil)
		def.Command = "msb"
		def.Args = []string{"rm", "--force", name}
		return taskVal(def)

	case "microsandbox.workstation":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2106", "microsandbox.workstation(name, config = ...) takes 1 positional argument plus guest options", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2106", "invalid microsandbox name", "")
			return invalidVal()
		}
		extra := map[string]ast.Field{}
		def := c.parseHostTaskNamed(call.Named, sc, extra)
		nested, ok := c.nestedWorkstationArgs(extra, call.Span, sc)
		if !ok {
			return invalidVal()
		}
		def.Command = "msb"
		def.Args = append([]string{"exec", name, "--"}, nested...)
		return taskVal(def)

	default:
		c.bag.Add(call.Span, "E2106", fmt.Sprintf("unknown microsandbox helper %q", fn), "")
		return invalidVal()
	}
}

func (c *compiler) evalCuaCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	extra := map[string]ast.Field{}
	def := c.parseHostTaskNamed(call.Named, sc, extra)
	cli := "cua"
	python := "python3"
	if f, ok := extra["cli"]; ok {
		if v, ok := c.evalString(f.Value, sc, "cli"); ok && ir.ValidPositional(v) {
			cli = v
		} else {
			c.bag.Add(f.Value.GetSpan(), "E2107", "invalid cua cli executable", "")
		}
		delete(extra, "cli")
	}
	if f, ok := extra["python"]; ok {
		if v, ok := c.evalString(f.Value, sc, "python"); ok && ir.ValidPositional(v) {
			python = v
		} else {
			c.bag.Add(f.Value.GetSpan(), "E2107", "invalid cua python executable", "")
		}
		delete(extra, "python")
	}

	switch fn {
	case "cua.create":
		if len(call.Args) != 2 {
			c.bag.Add(call.Span, "E2107", "cua.create(name, image, ...) takes 2 positional arguments", "")
			return invalidVal()
		}
		name, ok1 := c.evalString(call.Args[0], sc, "name")
		image, ok2 := c.evalString(call.Args[1], sc, "image")
		if !ok1 || !ok2 || !ir.ValidInstanceName(name) || !ir.ValidPositional(image) {
			c.bag.Add(call.Span, "E2107", "invalid cua.create name or image", "")
			return invalidVal()
		}
		args := []string{"sandbox", "launch", "--local", "--name", name}
		for k, f := range extra {
			switch k {
			case "vm":
				if b, ok := c.evalBool(f.Value, sc, "vm"); ok && b {
					args = append(args, "--vm")
				}
			case "cpus":
				if n, ok := c.evalInt(f.Value, sc, "cpus"); ok {
					if n < 1 {
						c.bag.Add(f.Value.GetSpan(), "E2107", "invalid Cua CPU count", "")
					} else {
						args = append(args, "--cpu", strconv.FormatInt(n, 10))
					}
				}
			case "memory":
				if v, ok := c.evalString(f.Value, sc, "memory"); ok {
					if !ir.ValidCuaSize(v) {
						c.bag.Add(f.Value.GetSpan(), "E2107", "Cua memory requires explicit MB or GB units", "")
					} else {
						args = append(args, "--memory", v)
					}
				}
			case "disk":
				if v, ok := c.evalString(f.Value, sc, "disk"); ok {
					if !ir.ValidCuaSize(v) {
						c.bag.Add(f.Value.GetSpan(), "E2107", "Cua disk requires explicit MB or GB units", "")
					} else {
						args = append(args, "--disk", v)
					}
				}
			default:
				c.bag.Add(f.KeySpan, "E2107", fmt.Sprintf("unknown cua.create option %q", k), "")
			}
		}
		args = append(args, image)
		def.Command = cli
		def.Args = args
		return taskVal(def)

	case "cua.status", "cua.suspend", "cua.resume", "cua.restart", "cua.vnc", "cua.remove":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2107", fn+"(name) takes 1 positional argument", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2107", "invalid Cua sandbox name", "")
			return invalidVal()
		}
		opMap := map[string][]string{
			"cua.status":  {"sandbox", "info", "--local", "--json", name},
			"cua.suspend": {"sandbox", "suspend", "--local", name},
			"cua.resume":  {"sandbox", "resume", "--local", name},
			"cua.restart": {"sandbox", "restart", "--local", name},
			"cua.vnc":     {"sandbox", "vnc", "--local", name},
			"cua.remove":  {"sandbox", "delete", "--local", "--force", name},
		}
		def.Command = cli
		def.Args = opMap[fn]
		return taskVal(def)

	case "cua.exec", "cua.workstation", "cua.screenshot", "cua.click", "cua.type", "cua.key", "cua.scroll":
		if len(call.Args) < 1 {
			c.bag.Add(call.Span, "E2107", fn+" requires sandbox name", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "name")
		if !ok || !ir.ValidInstanceName(name) {
			c.bag.Add(call.Span, "E2107", "invalid Cua sandbox name", "")
			return invalidVal()
		}
		var payload []any
		opName := strings.TrimPrefix(fn, "cua.")
		switch fn {
		case "cua.exec":
			if len(call.Args) != 2 {
				c.bag.Add(call.Span, "E2107", "cua.exec(name, command) takes 2 arguments", "")
				return invalidVal()
			}
			cmd, ok := c.evalStringList(call.Args[1], sc, "command")
			if !ok || len(cmd) == 0 || cmd[0] == "" {
				c.bag.Add(call.Span, "E2107", "cua.exec requires a non-empty command list", "")
				return invalidVal()
			}
			for _, a := range cmd {
				payload = append(payload, a)
			}
		case "cua.workstation":
			nested, ok := c.nestedWorkstationArgs(extra, call.Span, sc)
			if !ok {
				return invalidVal()
			}
			opName = "exec"
			for _, a := range nested {
				payload = append(payload, a)
			}
		case "cua.screenshot":
			if len(call.Args) != 2 {
				c.bag.Add(call.Span, "E2107", "cua.screenshot(name, output) takes 2 arguments", "")
				return invalidVal()
			}
			out, ok := c.evalString(call.Args[1], sc, "output")
			if !ok || !ir.ValidPositional(out) {
				c.bag.Add(call.Span, "E2107", "invalid screenshot output path", "")
				return invalidVal()
			}
			payload = []any{out}
		case "cua.click":
			if len(call.Args) < 3 || len(call.Args) > 4 {
				c.bag.Add(call.Span, "E2107", "cua.click(name, x, y, [button]) takes 3 or 4 arguments", "")
				return invalidVal()
			}
			x, ok1 := c.evalInt(call.Args[1], sc, "x")
			y, ok2 := c.evalInt(call.Args[2], sc, "y")
			if !ok1 || !ok2 || x < 0 || y < 0 {
				c.bag.Add(call.Span, "E2107", "Cua coordinates must be non-negative integers", "")
				return invalidVal()
			}
			btn := "left"
			if len(call.Args) == 4 {
				var ok bool
				btn, ok = c.evalEnum(call.Args[3], sc, []string{"left", "right", "middle"})
				if !ok {
					return invalidVal()
				}
			}
			payload = []any{x, y, btn}
		case "cua.type":
			if len(call.Args) != 2 {
				c.bag.Add(call.Span, "E2107", "cua.type(name, text) takes 2 arguments", "")
				return invalidVal()
			}
			txt, ok := c.evalString(call.Args[1], sc, "text")
			if !ok || strings.ContainsRune(txt, 0) {
				c.bag.Add(call.Span, "E2107", "invalid Cua text", "")
				return invalidVal()
			}
			payload = []any{txt}
		case "cua.key":
			if len(call.Args) != 2 {
				c.bag.Add(call.Span, "E2107", "cua.key(name, keys) takes 2 arguments", "")
				return invalidVal()
			}
			keys, ok := c.evalStringList(call.Args[1], sc, "keys")
			if !ok || len(keys) == 0 {
				c.bag.Add(call.Span, "E2107", "Cua key combination cannot be empty", "")
				return invalidVal()
			}
			for _, k := range keys {
				payload = append(payload, k)
			}
		case "cua.scroll":
			if len(call.Args) != 5 {
				c.bag.Add(call.Span, "E2107", "cua.scroll(name, x, y, delta_x, delta_y) takes 5 arguments", "")
				return invalidVal()
			}
			x, ok1 := c.evalInt(call.Args[1], sc, "x")
			y, ok2 := c.evalInt(call.Args[2], sc, "y")
			dx, ok3 := c.evalInt(call.Args[3], sc, "delta_x")
			dy, ok4 := c.evalInt(call.Args[4], sc, "delta_y")
			if !ok1 || !ok2 || !ok3 || !ok4 || x < 0 || y < 0 {
				c.bag.Add(call.Span, "E2107", "invalid Cua scroll coordinates", "")
				return invalidVal()
			}
			payload = []any{x, y, dx, dy}
		}
		cuaArgs, err := cua.BuildComputerArgs(name, opName, payload)
		if err != nil {
			c.bag.Add(call.Span, "E2107", err.Error(), "")
			return invalidVal()
		}
		def.Command = cua.DefaultPython(python)
		def.Args = cuaArgs
		return taskVal(def)

	default:
		c.bag.Add(call.Span, "E2107", fmt.Sprintf("unknown cua helper %q", fn), "")
		return invalidVal()
	}
}

// --- Higher-level managed VM, mobile, and package-health modules ---

func (c *compiler) ownerDigest(name string) string {
	h := sha256.New()
	h.Write([]byte(c.ctx.ConfigDir))
	h.Write([]byte{0})
	h.Write([]byte(c.ctx.Machine))
	h.Write([]byte{0})
	h.Write([]byte(name))
	return hex.EncodeToString(h.Sum(nil))
}

func (c *compiler) validateCapacity(kind string, checks []struct {
	label string
	val   int64
	max   int64
}, span diag.Span) {
	for _, ch := range checks {
		if ch.val < 1 || ch.val > ch.max {
			c.bag.Add(span, "E2110", fmt.Sprintf("%s %s (%d) must be between 1 and %d", kind, ch.label, ch.val, ch.max), "")
		}
	}
}

func (c *compiler) evalLima(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	c.requirePlatform(ir.PlatformDarwin, "lima", s.Span, sc)
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidLimaName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2111", fmt.Sprintf("invalid Lima VM name %q", name), "use lowercase letters, digits, and '-' (max 30 chars)")
	}
	var (
		cpus        int64 = 4
		memoryGiB   int64 = 8
		bootDiskGiB int64 = 32
		userHome    string
		guestScript string
		cli         = "limactl"
		dependsOn   []string
		hasImage    bool
		imgURL      string
		imgSHA      string
		imgArch     string
		hasDataDisk bool
		diskPath    string
		dataSizeGiB int64
		storageOpts *lima.StorageOptions
	)
	for _, f := range s.Fields {
		switch f.Key {
		case "cpus":
			if n, ok := c.evalInt(f.Value, sc, "cpus"); ok {
				cpus = n
			}
		case "memory_gib":
			if n, ok := c.evalInt(f.Value, sc, "memory_gib"); ok {
				memoryGiB = n
			}
		case "boot_disk_gib":
			if n, ok := c.evalInt(f.Value, sc, "boot_disk_gib"); ok {
				bootDiskGiB = n
			}
		case "user_home":
			if v, ok := c.evalString(f.Value, sc, "user_home"); ok {
				if !ir.ValidAbsNonRootPath(v) {
					c.bag.Add(f.Value.GetSpan(), "E2111", "Lima user_home must be an absolute non-root path without spaces", "")
				}
				userHome = v
			}
		case "guest_script":
			if v, ok := c.evalString(f.Value, sc, "guest_script"); ok {
				if strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0) {
					c.bag.Add(f.Value.GetSpan(), "E2111", "invalid Lima guest_script", "")
				}
				guestScript = v
			}
		case "cli":
			if v, ok := c.evalString(f.Value, sc, "cli"); ok {
				cli = v
			}
		case "python":
			// Accepted for backward compatibility with TS configs; the Go runtime manages Lima natively.
			c.evalString(f.Value, sc, "python")
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2111", fmt.Sprintf("unknown field %q in lima", f.Key), "")
		}
	}

	for _, blk := range s.Blocks {
		switch blk.Name {
		case "image":
			hasImage = true
			for _, f := range blk.Fields {
				switch f.Key {
				case "url":
					imgURL, _ = c.evalString(f.Value, sc, "image.url")
				case "sha256":
					imgSHA, _ = c.evalString(f.Value, sc, "image.sha256")
				case "architecture":
					imgArch, _ = c.evalEnum(f.Value, sc, []string{"aarch64", "x86_64"})
				default:
					c.bag.Add(f.KeySpan, "E2111", fmt.Sprintf("unknown field %q in lima.image", f.Key), "")
				}
			}
			if !ir.ValidHTTPSURL(imgURL) || !ir.ValidSHA256Lower(imgSHA) {
				c.bag.Add(blk.Span, "E2111", "Lima image requires credential-free HTTPS url and lowercase 64-char sha256", "")
			}
			if imgArch == "" {
				c.bag.Add(blk.Span, "E2111", "Lima image requires 'architecture = aarch64 | x86_64'", "")
			}
		case "data_disk":
			hasDataDisk = true
			for _, f := range blk.Fields {
				switch f.Key {
				case "path":
					diskPath, _ = c.evalString(f.Value, sc, "data_disk.path")
				case "size_gib":
					dataSizeGiB, _ = c.evalInt(f.Value, sc, "data_disk.size_gib")
				default:
					c.bag.Add(f.KeySpan, "E2111", fmt.Sprintf("unknown field %q in lima.data_disk", f.Key), "")
				}
			}
			if !filepath.IsAbs(diskPath) || strings.ContainsAny(diskPath, "\x00\r\n") {
				c.bag.Add(blk.Span, "E2111", "Lima data_disk.path must be an absolute path", "")
			}
			for _, sb := range blk.Blocks {
				if sb.Name == "storage" {
					storageOpts = c.validateLimaStorage(sb, dataSizeGiB, sc)
				} else {
					c.bag.Add(sb.Span, "E2111", fmt.Sprintf("unknown block %q in lima.data_disk", sb.Name), "expected 'storage { ... }'")
				}
			}
		default:
			c.bag.Add(blk.Span, "E2111", fmt.Sprintf("unknown block %q in lima", blk.Name), "valid blocks: image, data_disk")
		}
	}

	if !hasImage || !hasDataDisk {
		c.bag.Add(s.Span, "E2111", "lima requires 'image { ... }' and 'data_disk { ... }' blocks", "")
	}
	if storageOpts == nil && guestScript == "" {
		c.bag.Add(s.Span, "E2111", "lima requires either 'data_disk.storage { ... }' or 'guest_script'", "")
	}
	c.validateCapacity("Lima", []struct {
		label string
		val   int64
		max   int64
	}{
		{"cpus", cpus, 64},
		{"memory_gib", memoryGiB, 1024},
		{"boot_disk_gib", bootDiskGiB, 65536},
		{"data_disk.size_gib", dataSizeGiB, 65536},
	}, s.Span)

	var scripts []string
	if storageOpts != nil {
		if rendered, err := lima.RenderStorage(storageOpts, int(dataSizeGiB)); err == nil {
			scripts = append(scripts, rendered)
		}
	}
	if guestScript != "" {
		scripts = append(scripts, guestScript)
	}
	guestCombined := ""
	if len(scripts) == 1 {
		guestCombined = scripts[0]
	} else if len(scripts) > 1 {
		var parts []string
		for _, sc := range scripts {
			parts = append(parts, "(\n"+sc+"\n)")
		}
		guestCombined = "set -e\n" + strings.Join(parts, "\n")
	}

	diskName := "ws-" + name
	vmCfg := lima.VMConfig{
		VMType: "vz",
		Plain:  true,
		Arch:   imgArch,
		CPUs:   int(cpus),
		Memory: fmt.Sprintf("%dGiB", memoryGiB),
		Disk:   fmt.Sprintf("%dGiB", bootDiskGiB),
		Images: []lima.VMImage{{
			Location: imgURL,
			Arch:     imgArch,
			Digest:   "sha256:" + imgSHA,
		}},
		Mounts:          []any{},
		Containerd:      lima.VMContainerd{User: false, System: false},
		AdditionalDisks: []lima.VMAdditionalDisk{{Name: diskName, Format: false}},
	}
	if userHome != "" {
		vmCfg.User = &lima.VMUserConfig{Home: userHome}
	}

	owner := c.ownerDigest(name)
	payloadObj := lima.Payload{
		Name:     name,
		DiskName: diskName,
		Config:   vmCfg,
		Owner:    owner,
		Path:     diskPath,
		Bytes:    dataSizeGiB * 1024 * 1024 * 1024,
		Guest:    guestCombined,
		Storage:  lima.Layout(storageOpts, int(dataSizeGiB)),
		CLI:      cli,
		LimaHome: filepath.Join(c.ctx.Home, ".lima"),
		State:    filepath.Join(c.ctx.Home, ".local", "state", "workstation", "lima", name),
	}
	payloadJSON, _ := json.Marshal(payloadObj)
	mkCmd := func(action string) ir.CommandSpec {
		return ir.CommandSpec{
			Command: "workstation",
			Args:    []string{"_runtime", "lima", string(payloadJSON), action},
		}
	}
	for _, action := range []string{"up", "stop", "status", "exec", "provision"} {
		cmd := mkCmd(action)
		c.addTask(name+":"+action, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("Lima %s: %s", name, action),
		}, s.Override, s.Span, sc)
	}
	checkCmd := mkCmd("check")
	upCmd := mkCmd("up")
	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      "lima-" + name,
		DependsOn: dependsOn,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{upCmd},
		},
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) validateLimaStorage(sb ast.SubBlock, sizeGiB int64, sc *evalScope) *lima.StorageOptions {
	var mountPoint, fs string
	var compression *string
	var vdoOpts *lima.VDOOptions
	for _, f := range sb.Fields {
		switch f.Key {
		case "mount_point":
			mountPoint, _ = c.evalString(f.Value, sc, "mount_point")
		case "filesystem":
			fs, _ = c.evalEnum(f.Value, sc, []string{"xfs", "ext4", "btrfs"})
		case "compression":
			if b, ok := f.Value.(*ast.BoolLit); ok && !b.Value {
				none := "none"
				compression = &none
			} else if v, ok := c.evalEnum(f.Value, sc, []string{"zstd", "lzo", "zlib"}); ok {
				comp := v
				compression = &comp
			}
		default:
			c.bag.Add(f.KeySpan, "E2112", fmt.Sprintf("unknown field %q in lima storage", f.Key), "")
		}
	}
	if !ir.ValidAbsNonRootPath(mountPoint) {
		c.bag.Add(sb.Span, "E2112", "storage mount_point must be an absolute non-root path without spaces", "")
	}
	for _, sub := range sb.Blocks {
		if sub.Name == "vdo" {
			if fs == "btrfs" {
				c.bag.Add(sub.Span, "E2112", "Btrfs uses native compression, not VDO", "")
				continue
			}
			if sizeGiB < 8 {
				c.bag.Add(sub.Span, "E2112", "VDO data disk must be at least 8 GiB", "")
			}
			vdo := &lima.VDOOptions{}
			for _, vf := range sub.Fields {
				switch vf.Key {
				case "compression":
					if b, ok := vf.Value.(*ast.BoolLit); ok && !b.Value {
						none := "none"
						vdo.Compression = &none
					} else if v, ok := c.evalEnum(vf.Value, sc, []string{"lz4"}); ok {
						comp := v
						vdo.Compression = &comp
					}
				case "deduplication":
					if b, ok := c.evalBool(vf.Value, sc, "deduplication"); ok {
						dedup := b
						vdo.Deduplication = &dedup
					}
				case "logical_size_gib":
					if n, ok := c.evalInt(vf.Value, sc, "logical_size_gib"); ok {
						if n < 1 || n > 65536 {
							c.bag.Add(vf.Value.GetSpan(), "E2112", "VDO logical_size_gib must be between 1 and 65536", "")
						} else {
							vdo.LogicalSizeGiB = int(n)
						}
					}
				default:
					c.bag.Add(vf.KeySpan, "E2112", fmt.Sprintf("unknown field %q in vdo", vf.Key), "")
				}
			}
			vdoOpts = vdo
		} else {
			c.bag.Add(sub.Span, "E2112", fmt.Sprintf("unknown block %q in storage", sub.Name), "")
		}
	}
	if fs != "btrfs" && compression != nil {
		c.bag.Add(sb.Span, "E2112", "XFS/ext4 compression must be configured through a 'vdo { ... }' block", "")
	}
	return &lima.StorageOptions{
		MountPoint:  mountPoint,
		Filesystem:  fs,
		Compression: compression,
		VDO:         vdoOpts,
	}
}

func (c *compiler) validateArtifactBlock(blk ast.SubBlock, allowMember bool, sc *evalScope) firecracker.Artifact {
	var a firecracker.Artifact
	for _, f := range blk.Fields {
		switch f.Key {
		case "url":
			a.URL, _ = c.evalString(f.Value, sc, blk.Name+".url")
		case "sha256":
			a.SHA256, _ = c.evalString(f.Value, sc, blk.Name+".sha256")
		case "member":
			if !allowMember {
				c.bag.Add(f.KeySpan, "E2113", fmt.Sprintf("%s must be an uncompressed file (cannot set 'member')", blk.Name), "")
				continue
			}
			if m, ok := c.evalString(f.Value, sc, blk.Name+".member"); ok {
				if !ir.ValidArchiveMember(m) {
					c.bag.Add(f.Value.GetSpan(), "E2113", fmt.Sprintf("invalid archive member %q", m), "")
				} else {
					a.Member = m
				}
			}
		default:
			c.bag.Add(f.KeySpan, "E2113", fmt.Sprintf("unknown field %q in %s", f.Key, blk.Name), "")
		}
	}
	if !ir.ValidHTTPSURL(a.URL) || !ir.ValidSHA256(a.SHA256) {
		c.bag.Add(blk.Span, "E2113", fmt.Sprintf("%s requires credential-free HTTPS url and 64-char sha256", blk.Name), "")
	}
	return a
}

func (c *compiler) evalFirecracker(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidVMName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2114", fmt.Sprintf("invalid Firecracker VM name %q", name), "")
	}
	return c.validateAndEmitFirecracker(name, s.Fields, s.Blocks, s.Override, s.Span, sc)
}

func (c *compiler) validateAndEmitFirecracker(name string, fields []ast.Field, blocks []ast.SubBlock, override bool, span diag.Span, sc *evalScope) Value {
	var (
		arch                                      string
		cpus                                      int64 = 2
		memoryMiB                                 int64 = 1024
		subnet                                    string
		dns                                       = "1.1.1.1"
		kernel, rootfs, binary                    firecracker.Artifact
		guest                                     firecracker.Guest
		macosHost                                 *firecracker.Host
		hasKernel, hasRootfs, hasBinary, hasGuest bool
	)
	for _, f := range fields {
		switch f.Key {
		case "architecture":
			arch, _ = c.evalEnum(f.Value, sc, []string{"x86_64", "aarch64"})
		case "cpus":
			if n, ok := c.evalInt(f.Value, sc, "cpus"); ok {
				cpus = n
			}
		case "memory_mib":
			if n, ok := c.evalInt(f.Value, sc, "memory_mib"); ok {
				memoryMiB = n
			}
		case "subnet":
			subnet, _ = c.evalString(f.Value, sc, "subnet")
		case "dns":
			dns, _ = c.evalString(f.Value, sc, "dns")
		default:
			c.bag.Add(f.KeySpan, "E2114", fmt.Sprintf("unknown field %q in firecracker", f.Key), "")
		}
	}
	for _, blk := range blocks {
		switch blk.Name {
		case "kernel":
			hasKernel = true
			kernel = c.validateArtifactBlock(blk, false, sc)
		case "rootfs":
			hasRootfs = true
			rootfs = c.validateArtifactBlock(blk, false, sc)
		case "binary":
			hasBinary = true
			binary = c.validateArtifactBlock(blk, true, sc)
		case "guest":
			hasGuest = true
			guest = c.validateGuestBlock(blk, sc)
		case "macos":
			h := &firecracker.Host{Provider: "lima"}
			for _, f := range blk.Fields {
				switch f.Key {
				case "provider":
					if v, ok := c.evalEnum(f.Value, sc, []string{"lima", "orb"}); ok {
						h.Provider = v
					}
				case "name":
					if v, ok := c.evalString(f.Value, sc, "macos.name"); ok {
						if !ir.ValidVMName(v) {
							c.bag.Add(f.Value.GetSpan(), "E2114", fmt.Sprintf("invalid Firecracker macOS host name %q", v), "")
						} else {
							h.Name = v
						}
					}
				default:
					c.bag.Add(f.KeySpan, "E2114", fmt.Sprintf("unknown field %q in macos host", f.Key), "")
				}
			}
			macosHost = h
		default:
			c.bag.Add(blk.Span, "E2114", fmt.Sprintf("unknown block %q in firecracker", blk.Name), "")
		}
	}
	if arch == "" {
		c.bag.Add(span, "E2114", "firecracker requires 'architecture = x86_64 | aarch64'", "")
	}
	if !hasKernel || !hasRootfs || !hasBinary || !hasGuest {
		c.bag.Add(span, "E2114", "firecracker requires kernel, rootfs, binary, and guest blocks", "")
	}
	if err := ir.ValidateFirecrackerSubnet(subnet); err != nil {
		c.bag.Add(span, "E2114", err.Error(), "example: subnet = \"10.200.0.0/30\"")
	}
	if _, ok := ir.ValidIPv4(dns); !ok {
		c.bag.Add(span, "E2114", fmt.Sprintf("invalid Firecracker DNS IPv4 address %q", dns), "")
	}
	c.validateCapacity("Firecracker", []struct {
		label string
		val   int64
		max   int64
	}{{"cpus", cpus, 32}, {"memory_mib", memoryMiB, 1048576}}, span)

	var host *firecracker.Host
	if c.effectivePlatform(sc) == ir.PlatformDarwin {
		if macosHost != nil {
			host = macosHost
		} else {
			host = &firecracker.Host{Provider: "lima"}
		}
	}

	var dependsOn []string
	prereqs, prereqErr := firecracker.HostResources(host)
	if prereqErr == nil {
		for _, prereq := range prereqs {
			prereqID := ir.ResourceID(prereq)
			dependsOn = append(dependsOn, prereqID)
			if sc.active {
				if _, exists := c.resIndex[prereqID]; !exists {
					c.addResource(prereq, true, span, sc)
				}
			}
		}
	}

	owner := c.ownerDigest(name)
	fcOpts := firecracker.VMOptions{
		Architecture: arch,
		Kernel:       kernel,
		Rootfs:       rootfs,
		Binary:       binary,
		Guest:        guest,
		CPUs:         int(cpus),
		MemoryMiB:    int(memoryMiB),
		Subnet:       subnet,
		DNS:          dns,
		MacOS:        macosHost,
	}
	script, renderErr := firecracker.RenderMicrovm(name, owner, fcOpts)
	mkCmd := func(op string) ir.CommandSpec {
		if renderErr != nil {
			return ir.CommandSpec{Command: "false"}
		}
		cmd, err := firecracker.HostCommand(host, script, op)
		if err != nil {
			return ir.CommandSpec{Command: "false"}
		}
		return cmd
	}
	for _, op := range []string{"up", "stop", "status", "provision", "exec", "destroy"} {
		cmd := mkCmd(op)
		c.addTask(name+":"+op, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("Firecracker %s: %s", name, op),
		}, override, span, sc)
	}
	checkCmd := mkCmd("check")
	upCmd := mkCmd("up")
	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      "firecracker-" + name,
		DependsOn: dependsOn,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{upCmd},
		},
	}
	id := c.addResource(res, override, span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) validateGuestBlock(blk ast.SubBlock, sc *evalScope) firecracker.Guest {
	var g firecracker.Guest
	hasWS := false
	for _, f := range blk.Fields {
		if f.Key == "config" {
			g.Config, _ = c.evalString(f.Value, sc, "guest.config")
		} else {
			c.bag.Add(f.KeySpan, "E2115", fmt.Sprintf("unknown field %q in guest block", f.Key), "")
		}
	}
	for _, sub := range blk.Blocks {
		if sub.Name == "workstation" {
			hasWS = true
			g.Workstation = c.validateArtifactBlock(sub, true, sc)
		} else {
			c.bag.Add(sub.Span, "E2115", fmt.Sprintf("unknown block %q in guest", sub.Name), "expected 'workstation { ... }'")
		}
	}
	if !hasWS || strings.TrimSpace(g.Config) == "" || strings.ContainsRune(g.Config, 0) {
		c.bag.Add(blk.Span, "E2115", "guest block requires non-empty 'config' and 'workstation { ... }' artifact", "")
	}
	return g
}

func (c *compiler) evalMicrosandbox(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidVMName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2116", fmt.Sprintf("invalid microsandbox VM name %q", name), "")
	}
	return c.validateAndEmitMicrosandbox(name, s.Fields, s.Blocks, s.Override, s.Span, sc)
}

func (c *compiler) resolveExecutable(value string) string {
	if strings.HasPrefix(value, "~/") {
		return filepath.Join(c.ctx.Home, value[2:])
	}
	if strings.Contains(value, "/") && !filepath.IsAbs(value) {
		return filepath.Join(c.ctx.ConfigDir, value)
	}
	return value
}

func (c *compiler) validateAndEmitMicrosandbox(name string, fields []ast.Field, blocks []ast.SubBlock, override bool, span diag.Span, sc *evalScope) Value {
	var (
		image     string
		arch      string
		cpus      int64 = 2
		memoryMiB int64 = 1024
		cli       = "msb"
		guest     firecracker.Guest
		hasGuest  bool
	)
	for _, f := range fields {
		switch f.Key {
		case "image":
			image, _ = c.evalString(f.Value, sc, "image")
		case "architecture":
			arch, _ = c.evalEnum(f.Value, sc, []string{"x86_64", "aarch64"})
		case "cpus":
			if n, ok := c.evalInt(f.Value, sc, "cpus"); ok {
				cpus = n
			}
		case "memory_mib":
			if n, ok := c.evalInt(f.Value, sc, "memory_mib"); ok {
				memoryMiB = n
			}
		case "cli":
			if v, ok := c.evalString(f.Value, sc, "cli"); ok {
				if !ir.ValidPositional(v) {
					c.bag.Add(f.Value.GetSpan(), "E2116", "invalid microsandbox cli executable", "")
				}
				cli = v
			}
		case "python":
			// Accepted for backward compatibility with TS configs; the Go runtime manages Microsandbox natively.
			if v, ok := c.evalString(f.Value, sc, "python"); ok {
				if !ir.ValidPositional(v) {
					c.bag.Add(f.Value.GetSpan(), "E2116", "invalid microsandbox python executable", "")
				}
			}
		default:
			c.bag.Add(f.KeySpan, "E2116", fmt.Sprintf("unknown field %q in microsandbox", f.Key), "")
		}
	}
	for _, blk := range blocks {
		if blk.Name == "guest" {
			hasGuest = true
			guest = c.validateGuestBlock(blk, sc)
		} else {
			c.bag.Add(blk.Span, "E2116", fmt.Sprintf("unknown block %q in microsandbox", blk.Name), "expected 'guest { ... }'")
		}
	}
	if !ir.ValidOCIImage(image) {
		c.bag.Add(span, "E2116", "managed microsandbox requires a fully qualified, digest-pinned OCI image (registry/repo@sha256:...)", "")
	}
	if arch == "" || !hasGuest {
		c.bag.Add(span, "E2116", "microsandbox requires 'architecture' and 'guest { ... }'", "")
	}
	c.validateCapacity("microVM", []struct {
		label string
		val   int64
		max   int64
	}{{"cpus", cpus, 32}, {"memory_mib", memoryMiB, 1048576}}, span)

	owner := c.ownerDigest(name)
	msbGuest := microsandbox.GuestSpec{
		Workstation: microsandbox.Artifact{
			URL:    guest.Workstation.URL,
			SHA256: guest.Workstation.SHA256,
			Member: guest.Workstation.Member,
		},
		Config: guest.Config,
	}
	desiredObj := map[string]any{
		"name":         name,
		"owner":        owner,
		"image":        image,
		"architecture": arch,
		"cpus":         int(cpus),
		"memoryMiB":    int(memoryMiB),
		"guest":        msbGuest,
	}
	desiredJSON, _ := json.Marshal(desiredObj)
	fpHash := sha256.New()
	fpHash.Write(desiredJSON)
	fpHash.Write([]byte("workstation-go-microsandbox-v1"))
	fingerprint := hex.EncodeToString(fpHash.Sum(nil))

	payloadObj := microsandbox.Payload{
		Name:         name,
		Owner:        owner,
		Image:        image,
		Architecture: arch,
		CPUs:         int(cpus),
		MemoryMiB:    int(memoryMiB),
		Guest:        msbGuest,
		Fingerprint:  fingerprint,
		CLI:          c.resolveExecutable(cli),
		Lock:         filepath.Join(c.ctx.Home, ".local", "state", "workstation", "microvm-locks", "microsandbox-"+name+".lock"),
	}
	payloadJSON, _ := json.Marshal(payloadObj)
	mkCmd := func(op string) ir.CommandSpec {
		return ir.CommandSpec{
			Command: "workstation",
			Args:    []string{"_runtime", "microsandbox", string(payloadJSON), op},
		}
	}
	for _, op := range []string{"up", "stop", "status", "provision", "exec", "destroy"} {
		cmd := mkCmd(op)
		c.addTask(name+":"+op, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("Microsandbox %s: %s", name, op),
		}, override, span, sc)
	}
	checkCmd := mkCmd("check")
	upCmd := mkCmd("up")
	res := ir.Resource{
		Kind: ir.KindProvision,
		Name: "microsandbox-" + name,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{upCmd},
		},
	}
	id := c.addResource(res, override, span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalMicrovm(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidVMName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2117", fmt.Sprintf("invalid microvm name %q", name), "")
	}
	backend := "auto"
	var sharedFields []ast.Field
	var guestBlock *ast.SubBlock
	var msbBlock *ast.SubBlock
	var fcBlock *ast.SubBlock

	for _, f := range s.Fields {
		if f.Key == "backend" {
			if v, ok := c.evalEnum(f.Value, sc, []string{"auto", "microsandbox", "firecracker"}); ok {
				backend = v
			}
			continue
		}
		sharedFields = append(sharedFields, f)
	}
	for i := range s.Blocks {
		blk := &s.Blocks[i]
		switch blk.Name {
		case "guest":
			guestBlock = blk
		case "microsandbox":
			msbBlock = blk
		case "firecracker":
			fcBlock = blk
		default:
			c.bag.Add(blk.Span, "E2117", fmt.Sprintf("unknown block %q in microvm", blk.Name), "valid blocks: guest, microsandbox, firecracker")
		}
	}

	resolved := backend
	if resolved == "auto" {
		if msbBlock == nil || fcBlock == nil {
			c.bag.Add(s.Span, "E2117", "microvm with backend = auto requires both 'microsandbox { ... }' and 'firecracker { ... }' blocks", "")
			return invalidVal()
		}
		if c.effectivePlatform(sc) == ir.PlatformDarwin {
			resolved = "microsandbox"
		} else {
			resolved = "firecracker"
		}
	}

	if resolved == "microsandbox" {
		if msbBlock == nil {
			c.bag.Add(s.Span, "E2117", "microvm backend microsandbox requires a 'microsandbox { ... }' block", "")
			return invalidVal()
		}
		allFields := append(append([]ast.Field{}, sharedFields...), msbBlock.Fields...)
		var allBlocks []ast.SubBlock
		if guestBlock != nil {
			allBlocks = append(allBlocks, *guestBlock)
		}
		allBlocks = append(allBlocks, msbBlock.Blocks...)
		return c.validateAndEmitMicrosandbox(name, allFields, allBlocks, s.Override, s.Span, sc)
	}
	if fcBlock == nil {
		c.bag.Add(s.Span, "E2117", "microvm backend firecracker requires a 'firecracker { ... }' block", "")
		return invalidVal()
	}
	allFields := append(append([]ast.Field{}, sharedFields...), fcBlock.Fields...)
	var allBlocks []ast.SubBlock
	if guestBlock != nil {
		allBlocks = append(allBlocks, *guestBlock)
	}
	allBlocks = append(allBlocks, fcBlock.Blocks...)
	return c.validateAndEmitFirecracker(name, allFields, allBlocks, s.Override, s.Span, sc)
}

func (c *compiler) evalAndroidEmulator(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidVMName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2118", fmt.Sprintf("invalid android_emulator name %q", name), "")
	}
	var (
		systemImage    string
		device         string
		sdkRoot        string
		toolsVer       = "latest"
		cpus           int64 = 2
		memoryMiB      int64 = 2048
		port           int64 = 5554
		headless       bool
		acceptLicenses bool
		timeout        int64 = 180
	)
	for _, f := range s.Fields {
		switch f.Key {
		case "system_image":
			systemImage, _ = c.evalString(f.Value, sc, "system_image")
		case "device":
			device, _ = c.evalString(f.Value, sc, "device")
		case "sdk_root":
			sdkRoot, _ = c.evalString(f.Value, sc, "sdk_root")
		case "tools_version":
			if v, ok := c.evalString(f.Value, sc, "tools_version"); ok {
				toolsVer = v
			}
		case "cpus":
			if n, ok := c.evalInt(f.Value, sc, "cpus"); ok {
				cpus = n
			}
		case "memory_mib":
			if n, ok := c.evalInt(f.Value, sc, "memory_mib"); ok {
				memoryMiB = n
			}
		case "port":
			if n, ok := c.evalInt(f.Value, sc, "port"); ok {
				port = n
			}
		case "headless":
			headless, _ = c.evalBool(f.Value, sc, "headless")
		case "accept_licenses":
			acceptLicenses, _ = c.evalBool(f.Value, sc, "accept_licenses")
		case "timeout_seconds":
			if n, ok := c.evalInt(f.Value, sc, "timeout_seconds"); ok {
				timeout = n
			}
		case "python":
			// Accepted for backward compatibility; native Go runtime manages mobile devices directly.
			c.evalString(f.Value, sc, "python")
		default:
			c.bag.Add(f.KeySpan, "E2118", fmt.Sprintf("unknown field %q in android_emulator", f.Key), "")
		}
	}
	if !ir.ValidAndroidImage(systemImage) {
		c.bag.Add(s.Span, "E2118", fmt.Sprintf("invalid Android system_image %q", systemImage), "example: system-images;android-35;google_apis;arm64-v8a")
	}
	if !ir.ValidAndroidDevice(device) {
		c.bag.Add(s.Span, "E2118", fmt.Sprintf("invalid Android device profile %q", device), "example: pixel_7")
	}
	if !ir.ValidAndroidDevice(toolsVer) {
		c.bag.Add(s.Span, "E2118", fmt.Sprintf("invalid Android tools_version %q", toolsVer), "")
	}
	if cpus < 1 || cpus > 32 || memoryMiB < 512 || memoryMiB > 32768 || port < 5554 || port > 5682 || port%2 != 0 {
		c.bag.Add(s.Span, "E2118", "invalid Android CPU (1-32), memory_mib (512-32768), or port (even 5554-5682)", "")
	}
	if timeout < 1 || timeout > 3600 {
		c.bag.Add(s.Span, "E2118", "timeout_seconds must be between 1 and 3600", "")
	}
	if sdkRoot == "" {
		if c.effectivePlatform(sc) == ir.PlatformDarwin {
			sdkRoot = "~/Library/Android/sdk"
		} else {
			sdkRoot = "~/Android/Sdk"
		}
	}
	resolvedSDK := ir.ExpandPath(sdkRoot, c.ctx, true)
	owner := c.ownerDigest(name)
	payload := mobile.Payload{
		Backend:        "android",
		Name:           name,
		Owner:          owner,
		Base:           filepath.Join(c.ctx.Home, ".local", "state", "workstation", "mobile", "android", name),
		Timeout:        int(timeout),
		RuntimeName:    fmt.Sprintf("ws-%s-%s", name, owner[:12]),
		SDKRoot:        resolvedSDK,
		ToolsVersion:   toolsVer,
		SystemImage:    systemImage,
		Device:         device,
		CPUs:           int(cpus),
		MemoryMiB:      int(memoryMiB),
		Port:           int(port),
		Headless:       headless,
		AcceptLicenses: acceptLicenses,
	}
	return c.emitMobile(payload, s.Override, s.Span, sc)
}

func (c *compiler) evalIOSSimulator(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	c.requirePlatform(ir.PlatformDarwin, "ios_simulator", s.Span, sc)
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidVMName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2119", fmt.Sprintf("invalid ios_simulator name %q", name), "")
	}
	var (
		runtime      string
		deviceType   string
		dlVersion    string
		developerDir string
		timeout      int64 = 180
	)
	for _, f := range s.Fields {
		switch f.Key {
		case "runtime":
			runtime, _ = c.evalString(f.Value, sc, "runtime")
		case "device_type":
			deviceType, _ = c.evalString(f.Value, sc, "device_type")
		case "download_runtime_version":
			dlVersion, _ = c.evalString(f.Value, sc, "download_runtime_version")
		case "developer_dir":
			developerDir, _ = c.evalString(f.Value, sc, "developer_dir")
		case "timeout_seconds":
			if n, ok := c.evalInt(f.Value, sc, "timeout_seconds"); ok {
				timeout = n
			}
		case "python":
			// Accepted for backward compatibility; native Go runtime manages mobile devices directly.
			c.evalString(f.Value, sc, "python")
		default:
			c.bag.Add(f.KeySpan, "E2119", fmt.Sprintf("unknown field %q in ios_simulator", f.Key), "")
		}
	}
	if !ir.ValidIOSRuntime(runtime) {
		c.bag.Add(s.Span, "E2119", fmt.Sprintf("invalid iOS runtime identifier %q", runtime), "example: com.apple.CoreSimulator.SimRuntime.iOS-18-0")
	}
	if !ir.ValidIOSDeviceType(deviceType) {
		c.bag.Add(s.Span, "E2119", fmt.Sprintf("invalid iOS device_type %q", deviceType), "example: com.apple.CoreSimulator.SimDeviceType.iPhone-16")
	}
	if dlVersion != "" {
		expectedRuntime := "com.apple.CoreSimulator.SimRuntime.iOS-" + strings.ReplaceAll(dlVersion, ".", "-")
		if !ir.ValidIOSVersion(dlVersion) || runtime != expectedRuntime {
			c.bag.Add(s.Span, "E2119", "download_runtime_version must match the iOS runtime identifier", "")
		}
	}
	if timeout < 1 || timeout > 3600 {
		c.bag.Add(s.Span, "E2119", "timeout_seconds must be between 1 and 3600", "")
	}
	if developerDir != "" {
		developerDir = ir.ExpandPath(developerDir, c.ctx, true)
	}
	owner := c.ownerDigest(name)
	payload := mobile.Payload{
		Backend:                "ios",
		Name:                   name,
		Owner:                  owner,
		Base:                   filepath.Join(c.ctx.Home, ".local", "state", "workstation", "mobile", "ios", name),
		Timeout:                int(timeout),
		RuntimeName:            fmt.Sprintf("ws-%s-%s", name, owner[:12]),
		Runtime:                runtime,
		DeviceType:             deviceType,
		DownloadRuntimeVersion: dlVersion,
		DeveloperDir:           developerDir,
	}
	return c.emitMobile(payload, s.Override, s.Span, sc)
}

func (c *compiler) emitMobile(payload mobile.Payload, override bool, span diag.Span, sc *evalScope) Value {
	payloadJSON, _ := json.Marshal(payload)
	mkCmd := func(action string) ir.CommandSpec {
		return ir.CommandSpec{
			Command: "workstation",
			Args:    []string{"_runtime", "mobile", string(payloadJSON), action},
		}
	}
	for _, action := range []string{"setup", "up", "stop", "status", "install", "exec", "destroy"} {
		cmd := mkCmd(action)
		c.addTask(payload.Name+":"+action, ir.TaskDefinition{
			Command:     cmd.Command,
			Args:        cmd.Args,
			Description: fmt.Sprintf("%s %s: %s", payload.Backend, payload.Name, action),
		}, override, span, sc)
	}
	checkCmd := mkCmd("check")
	setupCmd := mkCmd("setup")
	res := ir.Resource{
		Kind: ir.KindProvision,
		Name: payload.Backend + "-" + payload.Name,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{setupCmd},
		},
	}
	id := c.addResource(res, override, span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}

func (c *compiler) evalNPMHealth(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2120", fmt.Sprintf("invalid npm_health name %q", name), "")
	}
	var (
		tool       string
		pkg        string
		executable string
		nativePty  bool
		home       = c.ctx.Home
		envMap     map[string]string
		dependsOn  []string
	)
	for _, f := range s.Fields {
		switch f.Key {
		case "tool":
			tool, _ = c.evalString(f.Value, sc, "tool")
		case "package":
			pkg, _ = c.evalString(f.Value, sc, "package")
		case "executable":
			executable, _ = c.evalString(f.Value, sc, "executable")
		case "native_pty":
			nativePty, _ = c.evalBool(f.Value, sc, "native_pty")
		case "home":
			if v, ok := c.evalString(f.Value, sc, "home"); ok {
				home = ir.ExpandPath(v, c.ctx, false)
			}
		case "env", "environment":
			envMap, _ = c.evalStringMap(f.Value, sc, f.Key)
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2120", fmt.Sprintf("unknown field %q in npm_health", f.Key), "")
		}
	}
	if tool == "" || pkg == "" || len(dependsOn) == 0 {
		c.bag.Add(s.Span, "E2120", "npm_health requires 'tool', 'package', and 'depends_on'", "")
	}
	if !nativePty && (executable == "" || strings.Contains(executable, "/")) {
		c.bag.Add(s.Span, "E2120", "npm_health requires a bare 'executable' name unless 'native_pty = true'", "")
	}
	healthOpts := npmhealth.Options{
		Tool:        tool,
		Package:     pkg,
		Executable:  executable,
		NativePTY:   nativePty,
		Home:        home,
		Environment: envMap,
	}
	checkCmd := npmhealth.BuildCommand(healthOpts, false)
	repairCmd := npmhealth.BuildCommand(healthOpts, true)
	res := ir.Resource{
		Kind:      ir.KindProvision,
		Name:      name,
		DependsOn: dependsOn,
		Operation: &ir.ProvisionOperation{
			Type:   "check",
			Check:  &checkCmd,
			Repair: []ir.CommandSpec{repairCmd},
		},
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id}
}
