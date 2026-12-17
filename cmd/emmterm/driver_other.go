//go:build !(darwin && cgo)

package main

import "errors"

var errDriverMac = errors.New("the driver is for macOS only (and needs an emmterm built with cgo)")

func driverInstall() error   { return errDriverMac }
func driverUninstall() error { return errDriverMac }
func driverStatus() error    { return errDriverMac }
