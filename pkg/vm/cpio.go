//go:build darwin

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vm

import (
	"fmt"
	"io"
	"math"
)

// File type bits of a cpio newc entry's mode, as in stat(2).
const (
	cpioModeDirectory   = 0o040000
	cpioModeRegular     = 0o100000
	cpioModeSymlink     = 0o120000
	cpioModeCharDevice  = 0o020000
	cpioModeBlockDevice = 0o060000
	cpioModeFIFO        = 0o010000
)

// cpioEntry is one member of a cpio newc archive.
type cpioEntry struct {
	Name  string
	Mode  uint32
	UID   uint32
	GID   uint32
	Mtime int64
	// Inode ties hard links together: the kernel's initramfs unpacker links
	// a later entry with Links >= 2 to the earlier one with the same inode.
	Inode uint32
	Links uint32
	Size  int64
	// DeviceMajor and DeviceMinor are a device node's rdev.
	DeviceMajor uint32
	DeviceMinor uint32
}

// cpioWriter writes a cpio newc ("070701") archive, the format the Linux
// kernel unpacks as an initramfs.
type cpioWriter struct {
	w       io.Writer
	written int64
}

func newCPIOWriter(w io.Writer) *cpioWriter { return &cpioWriter{w: w} }

// WriteEntry writes e's header and name, then size bytes from data.
func (c *cpioWriter) WriteEntry(e cpioEntry, data io.Reader) error {
	// newc stores sizes and times in 32 bits.
	if e.Size < 0 || e.Size > math.MaxUint32 {
		return fmt.Errorf("cpio %s: %d bytes does not fit a newc entry (4 GiB at most)", e.Name, e.Size)
	}
	mtime := uint32(0)
	if e.Mtime > 0 && e.Mtime <= math.MaxUint32 {
		mtime = uint32(e.Mtime)
	}
	links := e.Links
	if links == 0 {
		links = 1
	}
	name := e.Name + "\x00"
	header := fmt.Sprintf("070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
		e.Inode, e.Mode, e.UID, e.GID, links, mtime, uint32(e.Size),
		0, 0, e.DeviceMajor, e.DeviceMinor, len(name), 0)
	if err := c.write([]byte(header + name)); err != nil {
		return err
	}
	if err := c.pad(); err != nil {
		return err
	}
	if e.Size > 0 {
		n, err := io.CopyN(c.w, data, e.Size)
		c.written += n
		if err != nil {
			return fmt.Errorf("cpio %s: %w", e.Name, err)
		}
	}
	return c.pad()
}

// Close writes the trailer entry; it does not close the underlying writer.
func (c *cpioWriter) Close() error {
	return c.WriteEntry(cpioEntry{Name: "TRAILER!!!"}, nil)
}

func (c *cpioWriter) write(b []byte) error {
	n, err := c.w.Write(b)
	c.written += int64(n)
	return err
}

func (c *cpioWriter) pad() error {
	if rem := c.written % 4; rem != 0 {
		return c.write(make([]byte, 4-rem))
	}
	return nil
}
