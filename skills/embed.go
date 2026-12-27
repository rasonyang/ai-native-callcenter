// SPDX-License-Identifier: Apache-2.0

// Package skills embeds the agent skill `aicc skill` prints. The skill has a
// directory of its own because a skill installer copies the whole directory
// SKILL.md is in; this file is therefore beside that directory, not in it.
package skills

import _ "embed"

// AICC is skills/aicc/SKILL.md, byte for byte. It lives in the binary so the
// skill a coding agent registers always matches the release that printed it.
//
//go:embed aicc/SKILL.md
var AICC []byte
