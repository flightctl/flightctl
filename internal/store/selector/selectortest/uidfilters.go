// Package selectortest checks the field selectors of the stores.
package selectortest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uidFilters has each field selector that takes the name of an object, with the
// one that takes its UID.
var uidFilters = map[string]string{
	"enrollmentCertificateName":        "enrollmentCertificateUid",
	"fleet":                            "fleetUid",
	"involvedObject.name":              "involvedObject.uid",
	"metadata.catalog":                 "metadata.catalogUid",
	"metadata.name":                    "metadata.uid",
	"metadata.owner":                   "metadata.ownerUid",
	"owner":                            "ownerUid",
	"spec.certificateName":             "status.certificateUid",
	"spec.repository":                  "repositoryUid",
	"spec.source.imageBuildRef":        "imageBuildUid",
	"status.enrollmentCertificateName": "status.enrollmentCertificateUid",
}

// otherFilters lists the field selectors that do not take the name of an object.
var otherFilters = []string{
	"actor",
	"cveId",
	"involvedObject.kind",
	"metadata.alias",
	"metadata.creationTimestamp",
	"metadata.labels.key",
	"metadata.labels.keyOrValue",
	"metadata.labels.value",
	"metadata.nameOrAlias",
	"reason",
	"severity",
	"spec.accessMode",
	"spec.category",
	"spec.deltaStorageTarget",
	"spec.format",
	"spec.registry",
	"spec.template.spec.os.image",
	"spec.type",
	"spec.url",
	"status.applicationsSummary.status",
	"status.approval.approved",
	"status.capabilities.osMode",
	"status.certificate",
	"status.conditions.ready.reason",
	"status.enrollmentCredential.override",
	"status.enrollmentCredential.revoked",
	"status.firmware.attempt.phase",
	"status.firmware.support.supported",
	"status.lastSeen",
	"status.lifecycle.status",
	"status.summary.status",
	"status.systemInfo.deltaEligible",
	"status.systemInfo.osMode",
	"status.updated.status",
	"status.updateStage",
	"type",
}

// RequireUIDFilters fails if a field selector takes the name of an object and
// there is none for its UID, or if nobody has decided what it takes. Add a new
// selector to uidFilters or otherFilters. ownerless is for objects that have no owner.
func RequireUIDFilters(t *testing.T, resolver selector.Resolver, ownerless bool) {
	t.Helper()
	names := map[string]bool{}
	for _, name := range resolver.List() {
		names[name.String()] = true
	}
	uids := map[string]bool{}
	for _, uid := range uidFilters {
		uids[uid] = true
	}
	for name := range names {
		uid, takesName := uidFilters[name]
		switch {
		case ownerless && name == "metadata.owner", uids[name], slices.Contains(otherFilters, name):
		case takesName:
			assert.True(t, names[uid], "the field selector %q needs a field selector %q", name, uid)
		default:
			assert.Failf(t, "unknown field selector", "decide if %q takes the name of an object", name)
		}
	}
}

// ModelsWithSelectors returns the names of the types in the Go files of a
// directory that define field selectors, so that no model stays unchecked.
func ModelsWithSelectors(t *testing.T, directory string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(directory, "*.go"))
	require.NoError(t, err)
	var models []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(source, func(node ast.Node) bool {
			if spec, ok := node.(*ast.TypeSpec); ok && hasSelectors(spec) {
				models = append(models, spec.Name.Name)
			}
			return true
		})
	}
	return models
}

func hasSelectors(spec *ast.TypeSpec) bool {
	structure, ok := spec.Type.(*ast.StructType)
	if !ok {
		return false
	}
	return slices.ContainsFunc(structure.Fields.List, func(field *ast.Field) bool {
		if field.Tag != nil && strings.Contains(field.Tag.Value, `selector:"`) {
			return true
		}
		if len(field.Names) > 0 {
			return false
		}
		embedded := field.Type
		if qualified, ok := embedded.(*ast.SelectorExpr); ok {
			embedded = qualified.Sel
		}
		name, ok := embedded.(*ast.Ident)
		return ok && (name.Name == "Resource" || name.Name == "NamedResource")
	})
}
