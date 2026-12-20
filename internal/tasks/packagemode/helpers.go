package packagemode

import "github.com/samber/lo"

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	return lo.ToPtr(*value)
}
