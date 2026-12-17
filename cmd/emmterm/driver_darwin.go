//go:build darwin && cgo

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"emmterm/internal/cmdriver"
	"emmterm/internal/vport"
)

func driverInstall() error {
	dir, err := cmdriver.Dir()
	if err != nil {
		return err
	}
	st, err := cmdriver.Installed(dir)
	if err != nil {
		return err
	}
	if st == cmdriver.Same && vport.DriverStatus() == nil {
		fmt.Println("The driver is installed already, and it works.")
		return nil
	}
	if err := cmdriver.Install(dir); err != nil {
		return err
	}
	fmt.Println("installed in", filepath.Join(dir, "emmterm.plugin"))
	if err := cmdriver.StopServer(); err != nil {
		return fmt.Errorf("%w; the driver is used after you log in the next time", err)
	}
	if err := vport.DriverStatus(); err != nil { // (starts the server again)
		return fmt.Errorf("installed, but macOS does not use it: %w", err)
	}
	fmt.Println("The Mac's MIDI server was restarted and has loaded it. Restart the programs that use MIDI, a running emmterm too.")
	return nil
}

func driverUninstall() error {
	dir, err := cmdriver.Dir()
	if err != nil {
		return err
	}
	if st, _ := cmdriver.Installed(dir); st == cmdriver.Missing {
		fmt.Println("The driver is not installed.")
		return nil
	}
	if err := cmdriver.Uninstall(dir); err != nil {
		return err
	}
	if err := cmdriver.StopServer(); err != nil {
		return fmt.Errorf("%w; the driver is gone after you log in the next time", err)
	}
	// Without the driver: else the server would save its devices again.
	n, err := vport.ForgetDriverDevices(cmdriver.Forgotten)
	if err != nil {
		return err
	}
	fmt.Printf("The driver is removed, and %d of its devices from the MIDI settings. The Mac's MIDI server was restarted: restart the programs that use MIDI.\n", n)
	return nil
}

func driverStatus() error {
	dir, err := cmdriver.Dir()
	if err != nil {
		return err
	}
	st, err := cmdriver.Installed(dir)
	if err != nil && !errors.Is(err, cmdriver.ErrNotBuilt) {
		return err
	}
	switch {
	case st == cmdriver.Missing:
		fmt.Println("not installed")
		return nil
	case errors.Is(err, cmdriver.ErrNotBuilt):
		fmt.Fprintln(os.Stderr, "(cannot compare versions:", err.Error()+")")
	case st == cmdriver.Different:
		fmt.Println(`installed, but not the one in this emmterm: "emmterm driver install" replaces it`)
	}
	if err := vport.DriverStatus(); err != nil {
		return fmt.Errorf("installed, but not in use: %w", err)
	}
	fmt.Println("installed and working")
	return nil
}
