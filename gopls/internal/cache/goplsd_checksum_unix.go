// Copyright 2026 The goplsd Authors. All rights reserved.
// Use of this source code is governed by the goplsd repository MIT license.

//go:build !windows

package cache

import "syscall"

const privateNonblockingRead = syscall.O_NONBLOCK
