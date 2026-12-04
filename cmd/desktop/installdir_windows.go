package main

import "golang.org/x/sys/windows/registry"

// installLocation is where the GoDownloader installer installed the program ("" when not installed).
func installLocation() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("InstallLocation")
	if err != nil {
		return ""
	}
	return v
}
