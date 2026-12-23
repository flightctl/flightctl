package domain

import (
	"bytes"
	"text/template"
)

// ExecuteGoTemplateOnDevice renders a template against the device fields that
// are safe to expose to user-provided templates.
func ExecuteGoTemplateOnDevice(t *template.Template, dev *Device) (string, error) {
	var name string
	if dev.Metadata.Name != nil {
		name = *dev.Metadata.Name
	}
	devMap := map[string]interface{}{
		"metadata": map[string]interface{}{
			"name":   name,
			"labels": dev.Metadata.Labels,
		},
	}

	bound, err := t.Clone()
	if err != nil {
		return "", err
	}
	bound.Funcs(template.FuncMap{
		DeviceHasImageModeFunc: func() bool { return deviceHasImageMode(dev) },
	})

	buf := new(bytes.Buffer)
	if err := bound.Execute(buf, devMap); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func deviceHasImageMode(dev *Device) bool {
	if dev.Metadata.Labels == nil {
		return true
	}
	mode, ok := (*dev.Metadata.Labels)[DeviceLabelOsMode]
	if !ok {
		return true
	}
	return mode != string(OsModePackage)
}
