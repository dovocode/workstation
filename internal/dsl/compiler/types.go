package compiler

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/dovocode/workstation/internal/dsl/ast"
	"github.com/dovocode/workstation/internal/ir"
)

// ValKind identifies the static/runtime type of an evaluated DSL value.
type ValKind int

const (
	ValInvalid ValKind = iota
	ValString
	ValInt
	ValOctal
	ValBool
	ValNull
	ValList
	ValMap
	ValResource      // single resource handle (e.g. `let cfg = file ...`)
	ValResourceGroup // keyed group of resource handles (e.g. `let pkgs = tools mise ...`)
	ValTask          // task builder result (e.g. `docker.run(...)`)
	ValShellExpr     // shell runtime expression (sh.home, sh.var, sh.capture)
	ValShellCond     // shell runtime condition (command_exists, file, ...)
	ValNamespace     // built-in namespace (ctx, sh, docker, sbx, cua, microsandbox)
	ValBuiltinFn     // built-in function (e.g. sh.home, docker.run)
)

// Value is a strongly-typed compile-time value in the Workstation DSL.
type Value struct {
	Kind        ValKind
	Str         string
	Int         int64
	Bool        bool
	List        []Value
	Map         map[string]Value
	MapKeys     []string // deterministic insertion order
	ResourceID     string
	ResourceTarget string // optional resolved target path (e.g. for download/git_repo handles)
	ResourceIDs    []string
	ResourceBy  map[string]string // package/item name -> resource ID
	Task        *ir.TaskDefinition
	ShellVal    *ir.ShellValue
	ShellCond   *ir.ShellCondition
	Namespace   string
	FnName      string
}

func (k ValKind) String() string {
	switch k {
	case ValString:
		return "string"
	case ValInt:
		return "int"
	case ValOctal:
		return "octal"
	case ValBool:
		return "bool"
	case ValNull:
		return "null"
	case ValList:
		return "list"
	case ValMap:
		return "map"
	case ValResource:
		return "resource"
	case ValResourceGroup:
		return "resource_group"
	case ValTask:
		return "task"
	case ValShellExpr:
		return "shell_expr"
	case ValShellCond:
		return "shell_cond"
	case ValNamespace:
		return "namespace"
	case ValBuiltinFn:
		return "function"
	default:
		return "invalid"
	}
}

func strVal(s string) Value     { return Value{Kind: ValString, Str: s} }
func intVal(n int64) Value      { return Value{Kind: ValInt, Int: n} }
func octalVal(n int64) Value    { return Value{Kind: ValOctal, Int: n} }
func boolVal(b bool) Value      { return Value{Kind: ValBool, Bool: b} }
func nullVal() Value            { return Value{Kind: ValNull} }
func invalidVal() Value         { return Value{Kind: ValInvalid} }
func nsVal(name string) Value   { return Value{Kind: ValNamespace, Namespace: name} }
func fnVal(name string) Value   { return Value{Kind: ValBuiltinFn, FnName: name} }
func taskVal(t ir.TaskDefinition) Value {
	cp := t
	return Value{Kind: ValTask, Task: &cp}
}

// ToConfigValue converts a DSL value into a plain Go JSON/YAML/TOML-compatible value.
func (v Value) ToConfigValue(allowNull bool) (any, error) {
	switch v.Kind {
	case ValString:
		return v.Str, nil
	case ValInt:
		return v.Int, nil
	case ValBool:
		return v.Bool, nil
	case ValNull:
		if !allowNull {
			return nil, fmt.Errorf("null is not representable in this format")
		}
		return nil, nil
	case ValList:
		out := make([]any, len(v.List))
		for i, item := range v.List {
			cv, err := item.ToConfigValue(allowNull)
			if err != nil {
				return nil, err
			}
			out[i] = cv
		}
		return out, nil
	case ValMap:
		out := make(map[string]any, len(v.Map))
		for _, k := range v.MapKeys {
			cv, err := v.Map[k].ToConfigValue(allowNull)
			if err != nil {
				return nil, fmt.Errorf("key %q: %w", k, err)
			}
			out[k] = cv
		}
		return out, nil
	default:
		return nil, fmt.Errorf("value of type %s cannot be serialized as configuration data", v.Kind)
	}
}

// FromConfigValue converts parsed JSON or TOML data into a strongly-typed DSL Value.
func FromConfigValue(raw any) (Value, error) {
	switch x := raw.(type) {
	case nil:
		return nullVal(), nil
	case string:
		return strVal(x), nil
	case bool:
		return boolVal(x), nil
	case int:
		return intVal(int64(x)), nil
	case int64:
		return intVal(x), nil
	case float64:
		if math.Trunc(x) == x && x >= math.MinInt64 && x <= math.MaxInt64 {
			return intVal(int64(x)), nil
		}
		return Value{}, fmt.Errorf("non-integer number %v is not supported in .ws", x)
	case []any:
		items := make([]Value, len(x))
		for i, elem := range x {
			v, err := FromConfigValue(elem)
			if err != nil {
				return Value{}, fmt.Errorf("index %d: %w", i, err)
			}
			items[i] = v
		}
		return Value{Kind: ValList, List: items}, nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		m := make(map[string]Value, len(x))
		for _, k := range keys {
			v, err := FromConfigValue(x[k])
			if err != nil {
				return Value{}, fmt.Errorf("key %q: %w", k, err)
			}
			m[k] = v
		}
		return Value{Kind: ValMap, Map: m, MapKeys: keys}, nil
	default:
		return Value{}, fmt.Errorf("unsupported data type %T", raw)
	}
}

// CheckType verifies that a value conforms to an explicit `let` type annotation.
func CheckType(v Value, ref ast.TypeRef) error {
	if v.Kind == ValInvalid {
		return nil
	}
	switch ref.Name {
	case "any":
		return nil
	case "string":
		if v.Kind != ValString {
			return fmt.Errorf("expected string, got %s", v.Kind)
		}
		return nil
	case "int":
		if v.Kind != ValInt {
			return fmt.Errorf("expected int, got %s", v.Kind)
		}
		return nil
	case "octal":
		if v.Kind != ValOctal {
			return fmt.Errorf("expected octal (e.g. 0o600), got %s", v.Kind)
		}
		return nil
	case "bool":
		if v.Kind != ValBool {
			return fmt.Errorf("expected bool, got %s", v.Kind)
		}
		return nil
	case "null":
		if v.Kind != ValNull {
			return fmt.Errorf("expected null, got %s", v.Kind)
		}
		return nil
	case "list":
		if v.Kind != ValList {
			return fmt.Errorf("expected list, got %s", v.Kind)
		}
		if len(ref.Args) > 1 {
			return fmt.Errorf("list takes at most 1 type argument, got %d", len(ref.Args))
		}
		if len(ref.Args) == 1 {
			for i, item := range v.List {
				if err := CheckType(item, ref.Args[0]); err != nil {
					return fmt.Errorf("element %d: %w", i, err)
				}
			}
		}
		return nil
	case "map":
		if v.Kind != ValMap {
			return fmt.Errorf("expected map, got %s", v.Kind)
		}
		if len(ref.Args) != 0 && len(ref.Args) != 2 {
			return fmt.Errorf("map requires 2 type arguments map[string, V], got %d", len(ref.Args))
		}
		if len(ref.Args) == 2 {
			if ref.Args[0].Name != "string" {
				return fmt.Errorf("map keys must be string, got %s", ref.Args[0].Name)
			}
			for _, k := range v.MapKeys {
				if err := CheckType(v.Map[k], ref.Args[1]); err != nil {
					return fmt.Errorf("key %q: %w", k, err)
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown type %q", ref.Name)
	}
}

func formatTypeRef(ref ast.TypeRef) string {
	if len(ref.Args) == 0 {
		return ref.Name
	}
	parts := make([]string, len(ref.Args))
	for i, a := range ref.Args {
		parts[i] = formatTypeRef(a)
	}
	return fmt.Sprintf("%s[%s]", ref.Name, strings.Join(parts, ", "))
}
