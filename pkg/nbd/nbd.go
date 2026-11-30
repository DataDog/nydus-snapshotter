/*
 * Copyright (c) 2026. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

// Package nbd holds helpers of the nbd filesystem driver: a dedicated `nydusd nbd`
// serves the image of a RAFS instance as a read-only NBD device, mounted as EROFS on the
// host and attached as is to VM guests.
package nbd

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/containerd/log"
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

var sysBlockDir = "/sys/block"

// NBD ioctls from include/uapi/linux/nbd.h, encoded as _IO(0xab, nr):
// (0xab << 8) | nr. The kernel's switch matches the full encoded value.
const (
	nbdDisconnect = 0xab08 // NBD_DISCONNECT: ask a configured device to disconnect
	nbdClearSock  = 0xab04 // NBD_CLEAR_SOCK: drop sockets and clear the device configuration
)

// benignErrno reports ioctl errors that mean "nothing to reset" or "nothing
// attached": EINVAL and ENOTTY from the kernel on an unconfigured device,
// ENODEV on a device without sockets, EBUSY when a server is already
// attached (a live daemon).
func benignErrno(errno syscall.Errno) bool {
	return errno == syscall.EINVAL || errno == syscall.ENOTTY ||
		errno == syscall.ENODEV || errno == syscall.EBUSY
}

// IsConfigured reports whether the kernel has the device configured by a
// daemon session, revealed by the pid file the kernel creates on connect and
// removes on disconnect.
func IsConfigured(device string) bool {
	_, err := os.Stat(filepath.Join(sysBlockDir, filepath.Base(device), "pid"))
	return err == nil
}

// Reset clears any kernel-side configuration left on the device by a previous
// daemon. A daemon that dies without completing its disconnect handshake can
// leave the device half-configured, and the next daemon started on it may
// fail its NBD setup with EINVAL.
//
// The kernel is the source of truth for "is someone attached": it creates the
// sysfs pid file on connect and removes it when the configuration is torn
// down. A configured device is either served by a live daemon or — netlink
// mode — parked by the kernel awaiting takeover by a new daemon (the dead
// connection timeout requeues in-flight requests for the successor), so a
// device with a pid file must NOT be reset: that would cut off the live
// server or the pending takeover. Only devices without a pid are reset.
//
// Best-effort: the ioctl on an already clean device fails with EINVAL, which
// is ignored.
func Reset(device string) error {
	if IsConfigured(device) {
		// Attached or awaiting takeover: leave the kernel alone.
		return nil
	}

	f, err := os.OpenFile(device, os.O_RDWR, 0)
	if err != nil {
		return errors.Wrapf(err, "open %s", device)
	}
	defer f.Close()

	// NBD_CLEAR_SOCK is allowed on every device state, including
	// netlink-bound ones (the kernel only lets DISCONNECT and CLEAR_SOCK
	// through on those), and it is the one ioctl that drops any residual
	// socket configuration.
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), nbdClearSock, 0); errno != 0 && !benignErrno(errno) {
		log.L.Warnf("nbd ioctl %#x on %s failed: %v", nbdClearSock, device, errno)
	}
	return nil
}

// Allocate returns the lowest NBD device neither in inUse nor configured in the kernel.
func Allocate(inUse map[string]bool) (string, error) {
	paths, err := filepath.Glob(filepath.Join(sysBlockDir, "nbd*"))
	if err != nil {
		return "", err
	}
	index := func(p string) int {
		i, _ := strconv.Atoi(strings.TrimPrefix(filepath.Base(p), "nbd"))
		return i
	}
	slices.SortFunc(paths, func(a, b string) int { return index(a) - index(b) })
	for _, p := range paths {
		device := "/dev/" + filepath.Base(p)
		// The kernel keeps the pid of a configured device until it is disconnected.
		if inUse[device] || IsConfigured(device) {
			continue
		}
		return device, nil
	}
	return "", errors.New("no free NBD device, is the nbd module loaded with enough nbds_max?")
}
