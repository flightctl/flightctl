package v1beta1

import (
	"encoding/json"
	"fmt"
	"sort"
	"text/template"
	"text/template/parse"
)

// GatedTemplateFuncs are the template functions a renderer may be too old to
// have registered. A template calling one of them fails to parse on such a
// renderer, so the control plane only accepts a new use of one once every
// renderer is known to support it.
var GatedTemplateFuncs = []string{DeviceHasImageModeFunc}

// GatedFuncUse records one field of a fleet template whose value calls a
// gated template function.
//
// Value is kept so that a later submission can be compared against a stored
// one field by field: an unchanged value at an unchanged path is the fleet
// that is already stored, while the same value at a new path is a new use.
type GatedFuncUse struct {
	// Path is a dotted path into the fleet template spec, for example
	// "os.image" or "applications.0.name".
	Path string
	// Func is the gated function the value calls.
	Func string
	// Value is the field's value exactly as submitted.
	Value string
}

// FindGatedFuncUses returns every field of a fleet template device spec whose
// value actually calls a gated template function.
//
// Detection is by parsing, not by searching text: a value is parsed as a
// template and its syntax tree is walked for a function identifier in call
// position. Text that merely contains the name, a name inside a comment, a
// variable of that name and a field of that name are all left alone, because
// none of them is a call. Calls are found at any depth — inside if, with and
// range bodies, inside pipelines, inside parenthesized sub-expressions, and
// inside templates the value defines.
//
// Every string in the spec is examined rather than a fixed list of fields, so
// a templated field added later is covered without this code changing. A
// value that does not parse is skipped: the template validator rejects it on
// its own, and guessing at the intent of a broken template would be worse
// than leaving it to the validator.
func FindGatedFuncUses(spec *DeviceSpec) ([]GatedFuncUse, error) {
	if spec == nil {
		return nil, nil
	}
	// Walking the serialized form reaches every string the spec holds,
	// including fields this code does not know about by name.
	encoded, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("inspecting the fleet template for gated template functions: %w", err)
	}
	var generic any
	if err := json.Unmarshal(encoded, &generic); err != nil {
		return nil, fmt.Errorf("inspecting the fleet template for gated template functions: %w", err)
	}

	var uses []GatedFuncUse
	walkJSONStrings(generic, "", func(path, value string) {
		for _, name := range calledGatedFuncs(value) {
			uses = append(uses, GatedFuncUse{Path: path, Func: name, Value: value})
		}
	})
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].Path != uses[j].Path {
			return uses[i].Path < uses[j].Path
		}
		return uses[i].Func < uses[j].Func
	})
	return uses, nil
}

// walkJSONStrings visits every string in a decoded JSON document, with the
// dotted path that reaches it.
func walkJSONStrings(node any, path string, visit func(path, value string)) {
	switch typed := node.(type) {
	case string:
		visit(path, typed)
	case []any:
		for i, item := range typed {
			walkJSONStrings(item, joinPath(path, fmt.Sprintf("%d", i)), visit)
		}
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			walkJSONStrings(typed[key], joinPath(path, key), visit)
		}
	}
}

func joinPath(prefix, segment string) string {
	if prefix == "" {
		return segment
	}
	return prefix + "." + segment
}

// calledGatedFuncs returns the gated functions a value calls, in a stable
// order, or nothing when the value is not a template or calls none.
func calledGatedFuncs(value string) []string {
	parsed, err := template.New("t").
		Option("missingkey=zero").
		Funcs(GetGoTemplateFuncMap()).
		Parse(value)
	if err != nil {
		return nil
	}

	called := map[string]struct{}{}
	// A value may define associated templates besides itself, and a call can
	// hide in one of them, so every tree the parse produced is walked.
	for _, associated := range parsed.Templates() {
		if associated.Tree == nil {
			continue
		}
		walkTemplateIdentifiers(associated.Tree.Root, func(name string) {
			for _, gated := range GatedTemplateFuncs {
				if name == gated {
					called[name] = struct{}{}
				}
			}
		})
	}
	if len(called) == 0 {
		return nil
	}
	names := make([]string, 0, len(called))
	for name := range called {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// walkTemplateIdentifiers visits every function identifier in a parsed
// template, at any depth.
//
// Only parse.IdentifierNode is reported. A variable is a VariableNode and a
// field is a FieldNode, so neither is mistaken for a call to a function of
// the same name, and comments carry no node at all.
func walkTemplateIdentifiers(node parse.Node, visit func(name string)) {
	switch typed := node.(type) {
	case nil:
		return
	case *parse.ListNode:
		if typed == nil {
			return
		}
		for _, child := range typed.Nodes {
			walkTemplateIdentifiers(child, visit)
		}
	case *parse.ActionNode:
		walkTemplateIdentifiers(typed.Pipe, visit)
	case *parse.IfNode:
		walkTemplateBranch(&typed.BranchNode, visit)
	case *parse.RangeNode:
		walkTemplateBranch(&typed.BranchNode, visit)
	case *parse.WithNode:
		walkTemplateBranch(&typed.BranchNode, visit)
	case *parse.TemplateNode:
		walkTemplateIdentifiers(typed.Pipe, visit)
	case *parse.PipeNode:
		if typed == nil {
			return
		}
		for _, cmd := range typed.Cmds {
			walkTemplateIdentifiers(cmd, visit)
		}
	case *parse.CommandNode:
		if typed == nil {
			return
		}
		for _, arg := range typed.Args {
			walkTemplateIdentifiers(arg, visit)
		}
	case *parse.IdentifierNode:
		if typed == nil {
			return
		}
		visit(typed.Ident)
	}
}

func walkTemplateBranch(branch *parse.BranchNode, visit func(name string)) {
	if branch == nil {
		return
	}
	walkTemplateIdentifiers(branch.Pipe, visit)
	if branch.List != nil {
		walkTemplateIdentifiers(branch.List, visit)
	}
	if branch.ElseList != nil {
		walkTemplateIdentifiers(branch.ElseList, visit)
	}
}

// NewGatedFuncUses returns the uses in submitted that are not already present,
// unchanged and at the same field, in stored.
//
// This is what lets a fleet that already carries a gated call keep being
// edited while the capability is off. An unrelated or metadata-only change
// leaves its gated fields untouched and so adds nothing. Removing a call, or
// rewriting it into a form that needs no gated function, only takes uses
// away. Anything else — a new call, the same call in a second field, the same
// call moved to a different field, or an edited value at the same field — is
// a new use, because none of those is a value an older renderer has already
// been living with.
func NewGatedFuncUses(stored, submitted []GatedFuncUse) []GatedFuncUse {
	existing := make(map[string]string, len(stored))
	for _, use := range stored {
		existing[use.Path+"\x00"+use.Func] = use.Value
	}
	var added []GatedFuncUse
	for _, use := range submitted {
		value, ok := existing[use.Path+"\x00"+use.Func]
		if ok && value == use.Value {
			continue
		}
		added = append(added, use)
	}
	return added
}
