package nvidia

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
)

const VersionFormat = "nvidia-bsp-triplet"

type Version [3]uint32

func ParseVersion(raw string) (Version, error) {
	var result Version
	parts := strings.SplitN(raw, ".", 4)
	if len(parts) != len(result) {
		return result, fmt.Errorf("expected three numeric BSP fields")
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return Version{}, fmt.Errorf("invalid numeric BSP field %d", i+1)
		}
		result[i] = uint32(value)
	}
	return result, nil
}

func (v Version) Compare(other Version) int {
	for i, value := range v {
		if order := cmp.Compare(value, other[i]); order != 0 {
			return order
		}
	}
	return 0
}

func (v Version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}
