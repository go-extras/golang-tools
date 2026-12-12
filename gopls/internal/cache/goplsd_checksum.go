// Copyright 2026 The goplsd Authors. All rights reserved.
// Use of this source code is governed by the goplsd repository MIT license.

package cache

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// privateWorkspaceChecksum reads only one bounded regular file, through a held
// directory. O_NONBLOCK prevents a last-component FIFO replacement from stalling
// before descriptor validation. A missing checksum is protected by empty bytes.
func privateWorkspaceChecksum(path string) (_ []byte, resultErr error) {
	const maximum = 16 << 20
	root, err := os.OpenRoot(filepath.Dir(path) + string(os.PathSeparator) + ".")
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	name := filepath.Base(path)
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > maximum {
		return nil, fmt.Errorf("private workspace checksum is not a bounded regular file")
	}
	file, err := root.OpenFile(name, os.O_RDONLY|privateNonblockingRead, 0)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) || opened.Size() > maximum {
		return nil, fmt.Errorf("private workspace checksum changed before reading")
	}
	content, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil {
		return nil, err
	}
	after, statErr := file.Stat()
	current, pathErr := root.Lstat(name)
	if err := errors.Join(statErr, pathErr); err != nil {
		return nil, err
	}
	if len(content) > maximum || !current.Mode().IsRegular() || !os.SameFile(opened, current) || !os.SameFile(opened, after) || after.Size() != opened.Size() || int64(len(content)) != after.Size() || !after.ModTime().Equal(opened.ModTime()) {
		return nil, fmt.Errorf("private workspace checksum changed during bounded read")
	}
	return content, nil
}
