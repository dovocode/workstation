package compiler

import (
	"fmt"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/resources"
	"github.com/dovocode/workstation/internal/secrets"
)

func (c *compiler) evalSecretCall(fn string, call *ast.CallExpr, sc *evalScope) Value {
	if len(call.Named) > 0 {
		c.bag.Add(call.Span, "E2130", fmt.Sprintf("%s() does not accept named arguments", fn), "")
		return invalidVal()
	}
	switch fn {
	case "secret.op":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2130", "secret.op() takes 1 argument: \"op://vault/item/field\"", "")
			return invalidVal()
		}
		ref, ok := c.evalString(call.Args[0], sc, "op reference")
		if !ok {
			return invalidVal()
		}
		if !strings.HasPrefix(ref, "op://") || len(strings.Split(strings.TrimPrefix(ref, "op://"), "/")) < 3 {
			c.bag.Add(call.Args[0].GetSpan(), "E2130", fmt.Sprintf("invalid 1Password secret reference %q", ref), `expected "op://<vault>/<item>/<field>"`)
			return invalidVal()
		}
		return strVal(secrets.Encode(secrets.Ref{Provider: secrets.ProviderOp, Key: ref}))

	case "secret.keychain":
		if len(call.Args) < 1 || len(call.Args) > 2 {
			c.bag.Add(call.Span, "E2130", "secret.keychain() takes 1 or 2 arguments: (service [, account])", "")
			return invalidVal()
		}
		service, ok := c.evalString(call.Args[0], sc, "service")
		if !ok || strings.TrimSpace(service) == "" {
			if ok {
				c.bag.Add(call.Args[0].GetSpan(), "E2130", "keychain service cannot be empty", "")
			}
			return invalidVal()
		}
		account := ""
		if len(call.Args) == 2 {
			account, ok = c.evalString(call.Args[1], sc, "account")
			if !ok {
				return invalidVal()
			}
		}
		return strVal(secrets.Encode(secrets.Ref{Provider: secrets.ProviderKeychain, Key: service, Account: account}))

	case "secret.pass":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2130", "secret.pass() takes 1 argument: pass entry path", "")
			return invalidVal()
		}
		entry, ok := c.evalString(call.Args[0], sc, "pass path")
		if !ok {
			return invalidVal()
		}
		if strings.TrimSpace(entry) == "" || strings.Contains(entry, "..") || strings.ContainsAny(entry, "\x00\n") {
			c.bag.Add(call.Args[0].GetSpan(), "E2130", fmt.Sprintf("invalid pass entry path %q", entry), "")
			return invalidVal()
		}
		return strVal(secrets.Encode(secrets.Ref{Provider: secrets.ProviderPass, Key: entry}))

	case "secret.env":
		if len(call.Args) != 1 {
			c.bag.Add(call.Span, "E2130", "secret.env() takes 1 argument: environment variable name", "")
			return invalidVal()
		}
		name, ok := c.evalString(call.Args[0], sc, "env variable")
		if !ok {
			return invalidVal()
		}
		if !ir.ValidateShellVar(name) {
			c.bag.Add(call.Args[0].GetSpan(), "E2130", fmt.Sprintf("invalid environment variable name %q", name), "")
			return invalidVal()
		}
		return strVal(secrets.Encode(secrets.Ref{Provider: secrets.ProviderEnv, Key: name}))

	default:
		c.bag.Add(call.Span, "E2130", fmt.Sprintf("unknown secret helper %q", fn), "")
		return invalidVal()
	}
}

func (c *compiler) evalDownload(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2131", fmt.Sprintf("invalid download name %q", name), "")
	}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2131", fmt.Sprintf("unexpected nested block %q in download", blk.Name), "")
	}
	res := ir.Resource{
		Kind: ir.KindDownload,
		Name: name,
	}
	for _, f := range s.Fields {
		switch f.Key {
		case "source":
			if v, ok := c.evalString(f.Value, sc, "source"); ok {
				if _, _, _, err := resources.ParseDownloadSource(v); err != nil {
					c.bag.Add(f.Value.GetSpan(), "E2131", err.Error(), `use https://..., github:owner/repo/asset@tag, or hf:org/repo/path@rev`)
				}
				res.Source = v
			}
		case "target":
			if v, ok := c.evalString(f.Value, sc, "target"); ok {
				res.Target = ir.ExpandPath(v, c.ctx, false)
			}
		case "sha256":
			if v, ok := c.evalString(f.Value, sc, "sha256"); ok {
				if !ir.ValidSHA256(v) {
					c.bag.Add(f.Value.GetSpan(), "E2131", fmt.Sprintf("invalid sha256 %q (expected 64 lowercase hex characters)", v), "")
				}
				res.SHA256 = strings.ToLower(v)
			}
		case "extract":
			if v, ok := c.evalEnum(f.Value, sc, []string{"none", "tar_gz", "tar_xz", "zip"}); ok {
				switch v {
				case "tar_gz":
					res.Extract = "tar-gz"
				case "tar_xz":
					res.Extract = "tar-xz"
				default:
					res.Extract = v
				}
			}
		case "include":
			if list, ok := c.evalStringList(f.Value, sc, "include"); ok {
				for _, entry := range list {
					if entry == "" || strings.Contains(entry, "..") || strings.HasPrefix(entry, "/") {
						c.bag.Add(f.Value.GetSpan(), "E2131", fmt.Sprintf("invalid archive include entry %q", entry), "")
					}
				}
				res.Include = list
			}
		case "mode":
			if m, ok := c.evalOctalMode(f.Value, sc); ok {
				res.Mode = &m
			}
		case "token":
			if v, ok := c.evalString(f.Value, sc, "token"); ok {
				res.Token = v
			}
		case "depends_on":
			res.DependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2131", fmt.Sprintf("unknown field %q in download", f.Key), "")
		}
	}
	if res.Source == "" || res.Target == "" {
		c.bag.Add(s.Span, "E2131", "download requires 'source' and 'target'", "")
	}
	if len(res.Include) > 0 && (res.Extract == "" || res.Extract == "none") {
		c.bag.Add(s.Span, "E2131", "'include' is only valid when 'extract' is set (tar_gz, tar_xz, or zip)", "")
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id, ResourceTarget: res.Target}
}

func (c *compiler) evalGitRepo(s *ast.ResourceBlockStmt, sc *evalScope) Value {
	name, ok := c.evalString(s.Name, sc, "name")
	if !ok {
		return invalidVal()
	}
	if !ir.ValidProvisionName(name) {
		c.bag.Add(s.Name.GetSpan(), "E2132", fmt.Sprintf("invalid git_repo name %q", name), "")
	}
	for _, blk := range s.Blocks {
		c.bag.Add(blk.Span, "E2132", fmt.Sprintf("unexpected nested block %q in git_repo", blk.Name), "")
	}
	res := ir.Resource{
		Kind: ir.KindGitRepo,
		Name: name,
	}
	for _, f := range s.Fields {
		switch f.Key {
		case "url":
			if v, ok := c.evalString(f.Value, sc, "url"); ok {
				if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\x00\n") {
					c.bag.Add(f.Value.GetSpan(), "E2132", fmt.Sprintf("invalid git_repo url %q", v), "")
				}
				res.URL = v
			}
		case "target":
			if v, ok := c.evalString(f.Value, sc, "target"); ok {
				res.Target = ir.ExpandPath(v, c.ctx, false)
			}
		case "ref":
			if v, ok := c.evalString(f.Value, sc, "ref"); ok {
				if strings.TrimSpace(v) == "" || strings.HasPrefix(v, "-") || strings.ContainsAny(v, "\x00\n ") {
					c.bag.Add(f.Value.GetSpan(), "E2132", fmt.Sprintf("invalid git ref %q", v), "")
				}
				res.Ref = v
			}
		case "depth":
			if d, ok := c.evalInt(f.Value, sc, "depth"); ok {
				if d < 1 {
					c.bag.Add(f.Value.GetSpan(), "E2132", "git_repo depth must be >= 1", "")
				}
				res.Depth = int(d)
			}
		case "submodules":
			if b, ok := c.evalBool(f.Value, sc, "submodules"); ok {
				res.Submodules = b
			}
		case "depends_on":
			res.DependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2132", fmt.Sprintf("unknown field %q in git_repo", f.Key), "")
		}
	}
	if res.URL == "" || res.Target == "" {
		c.bag.Add(s.Span, "E2132", "git_repo requires 'url' and 'target'", "")
	}
	id := c.addResource(res, s.Override, s.Span, sc)
	return Value{Kind: ValResource, ResourceID: id, ResourceTarget: res.Target}
}

func (c *compiler) evalEditorExtensions(s *ast.EditorExtensionsStmt, sc *evalScope) Value {
	editor := strings.ToLower(strings.TrimSpace(s.Editor))
	switch editor {
	case "vscode", "cursor", "windsurf", "codium":
	default:
		c.bag.Add(s.Span, "E2133", fmt.Sprintf("unknown editor %q in editor_extensions", s.Editor), "valid editors: vscode, cursor, windsurf, codium")
		return invalidVal()
	}
	exts, ok := c.evalStringList(s.Extensions, sc, "extensions")
	if !ok {
		return invalidVal()
	}
	ownership := ir.OwnershipAdopt
	binary := ""
	var dependsOn []string
	for _, f := range s.Fields {
		switch f.Key {
		case "ownership":
			if pol, ok := c.evalEnum(f.Value, sc, []string{"adopt", "own"}); ok {
				ownership = ir.PackageOwnership(pol)
			}
		case "binary":
			if v, ok := c.evalString(f.Value, sc, "binary"); ok {
				binary = v
			}
		case "depends_on":
			dependsOn = c.evalDependsOn(f.Value, sc)
		default:
			c.bag.Add(f.KeySpan, "E2133", fmt.Sprintf("unknown field %q in editor_extensions", f.Key), "")
		}
	}
	byName := make(map[string]string, len(exts))
	ids := make([]string, 0, len(exts))
	for _, extID := range exts {
		if strings.TrimSpace(extID) == "" || !strings.Contains(extID, ".") || strings.ContainsAny(extID, " \t\n\x00") {
			c.bag.Add(s.Extensions.GetSpan(), "E2133", fmt.Sprintf("invalid extension ID %q (expected publisher.name)", extID), "")
			continue
		}
		res := ir.Resource{
			Kind:         ir.KindEditorExtension,
			Editor:       editor,
			EditorBinary: binary,
			Name:         extID,
			Ownership:    ownership,
			DependsOn:    dependsOn,
		}
		id := c.addResource(res, s.Override, s.Span, sc)
		byName[extID] = id
		ids = append(ids, id)
	}
	return Value{Kind: ValResourceGroup, ResourceIDs: ids, ResourceBy: byName}
}
