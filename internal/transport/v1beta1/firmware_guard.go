package transportv1beta1

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	convertv1beta1 "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api_server/versioning"
	"github.com/flightctl/flightctl/internal/transport"
)

const firmwareUnsupportedMessage = convertv1beta1.FirmwareRejectionMessage

var firmwarePatchPaths = []string{
	"/spec/firmware",
	"/spec/template/spec/firmware",
}

// RejectFirmware rejects public v1beta1 writes that try to use the private
// firmware surface. It must run after OpenAPI request validation.
func RejectFirmware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isFirmwareGuardedRoute(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			transport.WriteJSONErrorForVersion(w, versioning.V1Beta1, "failed to read request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		if requestContainsFirmware(r.Method, body) {
			transport.WriteJSONErrorForVersion(w, versioning.V1Beta1, firmwareUnsupportedMessage, http.StatusBadRequest)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func isFirmwareGuardedRoute(method, path string) bool {
	path = strings.TrimSuffix(path, "/")
	switch method {
	case http.MethodPost:
		return strings.HasSuffix(path, "/devices") || strings.HasSuffix(path, "/fleets")
	case http.MethodPut, http.MethodPatch:
		return hasResourceItemSuffix(path, "devices") || hasResourceItemSuffix(path, "fleets")
	default:
		return false
	}
}

func hasResourceItemSuffix(path, resource string) bool {
	marker := "/" + resource + "/"
	index := strings.LastIndex(path, marker)
	return index >= 0 && index+len(marker) < len(path) && !strings.Contains(path[index+len(marker):], "/")
}

func requestContainsFirmware(method string, body []byte) bool {
	if method == http.MethodPatch {
		return patchTargetsFirmware(body)
	}
	return writeTargetsFirmware(body)
}

func writeTargetsFirmware(body []byte) bool {
	var payload struct {
		Spec *struct {
			Firmware json.RawMessage `json:"firmware"`
			Template *struct {
				Spec *struct {
					Firmware json.RawMessage `json:"firmware"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Spec == nil {
		return false
	}
	if payload.Spec.Firmware != nil {
		return true
	}
	return payload.Spec.Template != nil && payload.Spec.Template.Spec != nil && payload.Spec.Template.Spec.Firmware != nil
}

func patchTargetsFirmware(body []byte) bool {
	var patch []struct {
		Path  string          `json:"path"`
		From  string          `json:"from"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		return false
	}
	for _, operation := range patch {
		for _, firmwarePath := range firmwarePatchPaths {
			if operation.Path == firmwarePath || strings.HasPrefix(operation.Path, firmwarePath+"/") {
				return true
			}
			if operation.From != "" {
				if operation.From == firmwarePath || strings.HasPrefix(operation.From, firmwarePath+"/") {
					return true
				}
				if _, ok := firmwareRelativePath(operation.From, firmwarePath); ok {
					return true
				}
			}
			if relativePath, ok := firmwareRelativePath(operation.Path, firmwarePath); ok &&
				patchValueContains(operation.Value, relativePath) {
				return true
			}
		}
	}
	return false
}

// firmwareRelativePath returns the path of firmware below an ancestor patch
// target. Replacing an ancestor is a public operation, but its value must not
// carry the private firmware field.
func firmwareRelativePath(target, firmwarePath string) (string, bool) {
	if target == "" {
		return strings.TrimPrefix(firmwarePath, "/"), true
	}
	target = strings.TrimSuffix(target, "/")
	if target == "" || !strings.HasPrefix(firmwarePath, target+"/") {
		return "", false
	}
	return strings.TrimPrefix(firmwarePath, target+"/"), true
}

func patchValueContains(value json.RawMessage, pointer string) bool {
	if len(value) == 0 {
		return false
	}
	var current any
	if err := json.Unmarshal(value, &current); err != nil {
		return false
	}
	for _, token := range strings.Split(pointer, "/") {
		object, ok := current.(map[string]any)
		if !ok {
			return false
		}
		next, found := object[token]
		if !found {
			for key, candidate := range object {
				if strings.EqualFold(key, token) {
					next, found = candidate, true
					break
				}
			}
		}
		if !found {
			return false
		}
		current = next
	}
	return true
}
