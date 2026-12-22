package commands

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const fileLimit = 1 << 20

func localFile(name string) ([]byte, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return nil, errors.New("use clean relative file paths")
	}
	var path string
	for _, part := range strings.Split(name, "/") {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || (path == name && (!info.Mode().IsRegular() || info.Size() > fileLimit)) {
			return nil, errors.New("sync expects regular files up to 1 MiB without symlinks")
		}
	}
	f, err := os.OpenInRoot(".", name)
	if err != nil {
		return nil, errors.New("cannot open workspace file")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, fileLimit+1))
	if err != nil || len(data) > fileLimit {
		return nil, errors.New("cannot read workspace file within limit")
	}
	return data, nil
}

func (c *Client) syncFiles(id string, names []string, out io.Writer, machine bool) error {
	if !idPattern.MatchString(id) || len(names) == 0 {
		return errors.New("use acc sync --sandbox ID FILE...")
	}
	path := "/v1/sandboxes/" + id + "/files"
	changed := 0
	for _, name := range names {
		data, err := localFile(name)
		if err != nil {
			return err
		}
		res, err := c.request("GET", path+"?path="+url.QueryEscape(name), nil, "", "application/octet-stream")
		if err == nil {
			remote, readErr := io.ReadAll(io.LimitReader(res.Body, fileLimit+1))
			res.Body.Close()
			if readErr != nil {
				return errors.New("incomplete remote file")
			}
			if bytes.Equal(data, remote) {
				continue
			}
		} else if !errors.Is(err, errNotFound) {
			return err
		}
		// encoding/json encodes byte slices as base64.
		res, err = c.request("PUT", path, map[string]any{"path": name, "content": data, "encoding": "base64"}, "", "application/json")
		if err != nil {
			return err
		}
		res.Body.Close()
		changed++
	}
	return emit(out, machine, fmt.Sprintf("%d uploaded, %d unchanged", changed, len(names)-changed), map[string]int{"uploaded": changed, "unchanged": len(names) - changed})
}
