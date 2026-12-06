// SPDX-License-Identifier: AGPL-3.0-only

package media

import (
	"encoding/json"
	"strings"
)

func jsonUnmarshal(data string, target any) error { return json.Unmarshal([]byte(data), target) }

func replaceOnce(value, old, replacement string) string {
	return strings.Replace(value, old, replacement, 1)
}
