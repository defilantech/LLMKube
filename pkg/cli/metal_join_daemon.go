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

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/defilantech/llmkube/pkg/metaljoin"
)

// macServiceAccount is the account a --system agent runs as.
type macServiceAccount struct {
	name     string
	uid, gid int
	home     string
}

// The range join picks a new service account's uid and gid from: below 500,
// where macOS keeps accounts that do not log in.
const (
	macServiceIDFirst = 300
	macServiceIDLast  = 499
)

// macServiceAccountRealName is the account's full name in System Settings.
const macServiceAccountRealName = "LLMKube Metal agent"

func sudoUIDFromEnv() int {
	uid, err := strconv.Atoi(os.Getenv("SUDO_UID"))
	if err != nil {
		return -1
	}
	return uid
}

// newMetalDaemonPaths are the files a --system join writes, under root.
func newMetalDaemonPaths(root string) metalAgentPaths {
	dir := filepath.Join(root, metalAgentSystemHome, "agent")
	logDir := filepath.Join(root, metalAgentSystemLogDir)
	return metalAgentPaths{
		Dir:         dir,
		Kubeconfig:  filepath.Join(dir, "kubeconfig"),
		Token:       filepath.Join(dir, "token"),
		Plist:       filepath.Join(root, metalAgentDaemonsDir, metalAgentLabel+".plist"),
		PlistBackup: filepath.Join(dir, metalAgentLabel+".plist.bak"),
		LogDir:      logDir,
		Log:         filepath.Join(logDir, "metal-agent.log"),
	}
}

// dsRecordNotFound is in dscl's error for a record that does not exist.
const dsRecordNotFound = "eDSRecordNotFound"

// readDSAttributes reads attributes of the local directory record at path
// (/Users/<name>), and reports whether the record exists.
func readDSAttributes(ctx context.Context, host metalHost, path string, names ...string) (map[string]string, bool,
	error) {
	out, err := host.dscl(ctx, append([]string{"-read", path}, names...)...)
	if err != nil {
		if strings.Contains(err.Error(), dsRecordNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	attrs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			attrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return attrs, true, nil
}

// readMacServiceAccount reads the account name, and reports whether it exists.
func readMacServiceAccount(ctx context.Context, host metalHost, name string) (macServiceAccount, bool, error) {
	attrs, found, err := readDSAttributes(ctx, host, "/Users/"+name, "UniqueID", "PrimaryGroupID",
		"NFSHomeDirectory")
	if err != nil || !found {
		return macServiceAccount{}, found, err
	}
	uid, uidErr := strconv.Atoi(attrs["UniqueID"])
	gid, gidErr := strconv.Atoi(attrs["PrimaryGroupID"])
	if uidErr != nil || gidErr != nil {
		return macServiceAccount{}, true, fmt.Errorf("the account %s has no numeric UniqueID and PrimaryGroupID "+
			"(dscl . -read /Users/%s)", name, name)
	}
	return macServiceAccount{name: name, uid: uid, gid: gid, home: attrs["NFSHomeDirectory"]}, true, nil
}

// usedMacIDs are the uids and gids the local directory has given out.
func usedMacIDs(ctx context.Context, host metalHost) (map[int]bool, error) {
	used := map[int]bool{}
	for _, list := range [][]string{{"/Users", "UniqueID"}, {"/Groups", "PrimaryGroupID"}} {
		out, err := host.dscl(ctx, append([]string{"-list"}, list...)...)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if id, err := strconv.Atoi(fields[len(fields)-1]); err == nil {
				used[id] = true
			}
		}
	}
	return used, nil
}

// ensureMacServiceAccount returns the account name, creating it when it is
// missing: hidden, with no password and no login shell, home at home, and a
// group of the same name. An existing account is used as it is.
func ensureMacServiceAccount(ctx context.Context, host metalHost, name, home string,
	log io.Writer) (macServiceAccount, error) {
	account, found, err := readMacServiceAccount(ctx, host, name)
	if err != nil {
		return macServiceAccount{}, fmt.Errorf("look up the account %s: %w; the join string has not been used",
			name, err)
	}
	if found {
		if account.uid == 0 {
			return macServiceAccount{}, fmt.Errorf("the account %s has uid 0, which is root; pick another "+
				"--service-user. The join string has not been used", name)
		}
		_, _ = fmt.Fprintf(log, "the agent runs as the existing account %s (uid %d)\n", name, account.uid)
		return account, nil
	}
	used, err := usedMacIDs(ctx, host)
	if err != nil {
		return macServiceAccount{}, fmt.Errorf("list the accounts' ids: %w; the join string has not been used", err)
	}
	id := 0
	for candidate := macServiceIDFirst; candidate <= macServiceIDLast; candidate++ {
		if !used[candidate] {
			id = candidate
			break
		}
	}
	if id == 0 {
		return macServiceAccount{}, fmt.Errorf("no uid between %d and %d is free for the account %s; create it "+
			"yourself and run join again. The join string has not been used", macServiceIDFirst, macServiceIDLast, name)
	}
	gid := id
	groupAttrs, groupFound, err := readDSAttributes(ctx, host, "/Groups/"+name, "PrimaryGroupID")
	if err != nil {
		return macServiceAccount{}, fmt.Errorf("look up the group %s: %w; the join string has not been used", name, err)
	}
	var creates [][]string
	if groupFound {
		if gid, err = strconv.Atoi(groupAttrs["PrimaryGroupID"]); err != nil {
			return macServiceAccount{}, fmt.Errorf("the group %s has no numeric PrimaryGroupID; the join string "+
				"has not been used", name)
		}
	} else {
		group := "/Groups/" + name
		creates = append(creates, []string{group}, []string{group, "PrimaryGroupID", strconv.Itoa(gid)},
			[]string{group, "RealName", macServiceAccountRealName}, []string{group, "Password", "*"})
	}
	user := "/Users/" + name
	creates = append(creates, []string{user}, []string{user, "UniqueID", strconv.Itoa(id)},
		[]string{user, "PrimaryGroupID", strconv.Itoa(gid)}, []string{user, "NFSHomeDirectory", home},
		[]string{user, "UserShell", "/usr/bin/false"}, []string{user, "RealName", macServiceAccountRealName},
		[]string{user, "Password", "*"}, []string{user, "IsHidden", "1"})
	for _, c := range creates {
		if _, err := host.dscl(ctx, append([]string{"-create"}, c...)...); err != nil {
			return macServiceAccount{}, fmt.Errorf("create the account %s: %w; the join string has not been used",
				name, err)
		}
	}
	_, _ = fmt.Fprintf(log, "created the account %s (uid %d, gid %d) for the agent, with no password or login "+
		"shell\n", name, id, gid)
	return macServiceAccount{name: name, uid: id, gid: gid, home: home}, nil
}

// prepareMetalDaemonDirs creates the directories a --system agent writes,
// owned by account: its home, state directory and model store (0700), and its
// log directory (0755).
func prepareMetalDaemonDirs(host metalHost, svc macAgentService, account macServiceAccount) error {
	for _, d := range []struct {
		path string
		perm os.FileMode
	}{
		{svc.home, 0o700},
		{svc.paths.Dir, 0o700},
		{filepath.Join(svc.home, "models"), 0o700},
		{svc.paths.LogDir, 0o755},
	} {
		if err := ensureAccountDir(host, d.path, d.perm, account); err != nil {
			return fmt.Errorf("%w; the join string has not been used", err)
		}
	}
	return nil
}

// ensureAccountDir makes path a directory with perm, owned by account. It
// refuses a symlink, which chmod would follow.
func ensureAccountDir(host metalHost, path string, perm os.FileMode, account macServiceAccount) error {
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if err := os.MkdirAll(path, perm); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return fmt.Errorf("set the mode of %s: %w", path, err)
	}
	if err := host.chown(path, account.uid, account.gid); err != nil {
		return fmt.Errorf("give %s to %s: %w", path, account.name, err)
	}
	return nil
}

// chownMetalAgentFiles gives files join wrote as root to account, which the
// agent reads them as and renews its token in.
func chownMetalAgentFiles(host metalHost, account macServiceAccount, files ...string) error {
	for _, f := range files {
		if err := host.chown(f, account.uid, account.gid); err != nil {
			return fmt.Errorf("give %s to %s: %w; once that is fixed, run: sudo chown %s %q", f, account.name, err,
				account.name, f)
		}
	}
	return nil
}

// macAccountOwning is the account that owns the state directory dir, which
// a --system join gave to the agent's account.
func macAccountOwning(ctx context.Context, host metalHost, dir, home string) (macServiceAccount, error) {
	uid, gid, err := host.fileOwner(dir)
	if err != nil {
		return macServiceAccount{}, err
	}
	if uid == 0 {
		return macServiceAccount{}, fmt.Errorf("%s belongs to root, not to the agent's account", dir)
	}
	account := macServiceAccount{name: strconv.Itoa(uid), uid: uid, gid: gid, home: home}
	if out, err := host.dscl(ctx, "-search", "/Users", "UniqueID", strconv.Itoa(uid)); err == nil {
		if fields := strings.Fields(out); len(fields) > 0 {
			account.name = fields[0]
		}
	}
	return account, nil
}

// runMacSystemLeave is leave for a --system join: it stops the LaunchDaemon
// or the formula's system service, runs stop-engines as the agent's account,
// and removes what join wrote, keeping the account and its home.
func runMacSystemLeave(ctx context.Context, host metalHost, out, errOut io.Writer) error {
	paths := newMetalDaemonPaths(host.systemRoot)
	home := filepath.Join(host.systemRoot, metalAgentSystemHome)
	node, namespace := metalLeaveTarget(paths.Kubeconfig)
	plist, err := readAgentService(paths.Plist, metalJoinPlistMarker)
	if err != nil {
		return err
	}
	brewJoined, err := readBrewJoinedConfig(ctx, host)
	if err != nil {
		return err
	}
	if brewJoined != nil && metaljoin.FlagValue(brewJoined.args, "kubeconfig", "") != paths.Kubeconfig {
		brewJoined = nil
	}
	var account macServiceAccount
	if plist.joined || brewJoined != nil {
		if account, err = macAccountOwning(ctx, host, paths.Dir, home); err != nil {
			return fmt.Errorf("find the agent's account, which stop-engines runs as: %w; nothing was removed", err)
		}
	}
	asAccount := host
	asAccount.runAgent = func(ctx context.Context, bin string, args []string, stdout, stderr io.Writer) error {
		return host.runAgentAs(ctx, bin, args, account, stdout, stderr)
	}
	removed := 0
	switch {
	case plist.joined:
		job := "system/" + metalAgentLabel
		if _, err := host.launchctl(ctx, "bootout", job); err != nil {
			_, _ = fmt.Fprintf(errOut, "the agent was not running (%v)\n", err)
		}
		if err := stopMetalEngines(ctx, asAccount, paths, job, out, errOut); err != nil {
			return err
		}
		removed, err = removeMetalJoinFiles([]string{paths.Plist, paths.Kubeconfig, paths.Token}, out)
	case brewJoined != nil:
		removed, err = leaveBrewAgent(ctx, asAccount, brewJoined, "system", paths, out, errOut)
	default:
		if plist.exists {
			_, _ = fmt.Fprintf(out, "left %s running: llmkube metal join did not install it\n", paths.Plist)
		}
		removed, err = removeMetalJoinFiles([]string{paths.Kubeconfig, paths.Token}, out)
	}
	if err != nil {
		return err
	}
	if !reportMetalLeave(out, host.noun(), removed, node, namespace) || account.uid == 0 {
		return nil
	}
	_, _ = fmt.Fprintf(out, "kept the account %s and %s, which holds the agent's ingress identity and models; to "+
		"delete the account: sudo dscl . -delete /Users/%s && sudo dscl . -delete /Groups/%s\n", account.name, home,
		account.name, account.name)
	return nil
}
