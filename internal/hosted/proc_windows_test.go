// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

//go:build windows

package hosted

import "os/exec"

func escapeGroup(*exec.Cmd) {}
