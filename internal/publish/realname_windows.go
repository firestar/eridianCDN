package publish

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func init() { entryName = windowsEntryName }

// windowsEntryName asks the file system: a search for a name also finds the
// entry by its short name and answers with the long one. rel has passed
// apiv1.ValidatePath, so it holds no wildcard.
func windowsEntryName(root *os.Root, rel string) (string, error) {
	p, err := filepath.Abs(filepath.Join(root.Name(), filepath.FromSlash(rel)))
	if err != nil {
		return "", err
	}
	name, err := windows.UTF16PtrFromString(extendedPath(p))
	if err != nil {
		return "", err
	}
	var d windows.Win32finddata
	h, err := windows.FindFirstFile(name, &d)
	if err != nil {
		return "", err
	}
	windows.FindClose(h)
	return windows.UTF16ToString(d.FileName[:]), nil
}
