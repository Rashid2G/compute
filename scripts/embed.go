// Package scripts embeds operational shell scripts required at runtime by computed.
package scripts

import _ "embed"

// InstallSH contains the raw bytes of scripts/install.sh served via GET /api/v1/join/install.sh.
//
//go:embed install.sh
var InstallSH []byte
