package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/coalaura/contain/internal/sessionwire"
	"golang.org/x/sys/unix"
)

func TestReplaceSessionMount(t *testing.T) {
	target := t.TempDir()

	// Retire the thread with its private namespace when the test returns.
	runtime.LockOSThread()

	err := unix.Unshare(unix.CLONE_NEWNS)
	if errors.Is(err, unix.EPERM) {
		t.Skip("mount namespaces require CAP_SYS_ADMIN")
	}

	if err != nil {
		t.Fatal(err)
	}

	err = unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, "")
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		err = unix.Mount("tmpfs", target, "tmpfs", 0, "size=1m")
		if err != nil {
			t.Fatal(err)
		}
	}

	err = replaceSessionMount(target, "tmpfs", unix.MS_NODEV, "size=1m")
	if err != nil {
		t.Fatal(err)
	}

	err = unix.Unmount(target, 0)
	if err != nil {
		t.Fatal(err)
	}

	err = detachMount(target)
	if !errors.Is(err, unix.EINVAL) {
		t.Fatalf("expected no inherited mount below replacement, got %v", err)
	}
}

func TestWorkspaceMountSelection(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	projects := filepath.Join(parent, "projects")

	var request sessionwire.Frame

	if needsWorkspaceMount(&request, workspace) || needsWorkspaceMount(&request, projects) {
		t.Fatal("plain session requested workspace mounts")
	}

	request.Mounts = []sessionwire.Mount{{Path: workspace + "/repo"}, {Path: "/shared"}, {Path: "/tmp"}}
	request.Snapshots = []string{projects + "-old/file"}

	if !needsWorkspaceMount(&request, workspace) || needsWorkspaceMount(&request, projects) {
		t.Fatal("workspace-only session should mount only /workspace")
	}

	request.Mounts = append(request.Mounts, sessionwire.Mount{Path: projects + "/nested/repo"})

	if !needsWorkspaceMount(&request, projects) {
		t.Fatal("missing projects mount for nested share")
	}

	request.Mounts = nil
	request.Snapshots = []string{projects + "/snapshot"}

	if needsWorkspaceMount(&request, workspace) || !needsWorkspaceMount(&request, projects) {
		t.Fatal("snapshot-only session should mount only /projects")
	}
}

func TestWorkspaceRootCleanup(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	projects := filepath.Join(parent, "projects")

	original := workspaceRoots
	workspaceRoots = [...]string{workspace, projects}

	t.Cleanup(func() {
		workspaceRoots = original
	})

	for _, root := range workspaceRoots {
		err := os.Mkdir(root, 0755)
		if err != nil {
			t.Fatal(err)
		}
	}

	snapshot := filepath.Join(projects, "old")

	err := os.WriteFile(snapshot, nil, 0600)
	if err != nil {
		t.Fatal(err)
	}

	cleanWorkspaceRoots()

	_, err = os.Stat(workspace)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale empty workspace: %v", err)
	}

	var plain sessionwire.Frame

	if !needsWorkspaceMount(&plain, projects) {
		t.Fatal("plain session would expose old snapshot")
	}

	var broker guestBroker

	request := sessionwire.Frame{Mounts: []sessionwire.Mount{{Path: workspace + "/repo"}}}
	broker.trackWorkspaceRoots(&request, 1)
	broker.trackWorkspaceRoots(&request, 1)

	err = os.Mkdir(workspace, 0755)
	if err != nil {
		t.Fatal(err)
	}

	broker.trackWorkspaceRoots(&request, -1)

	_, err = os.Stat(workspace)
	if err != nil {
		t.Fatalf("removed active workspace: %v", err)
	}

	if needsWorkspaceMount(&plain, workspace) {
		t.Fatal("empty mountpoint from another session requested a private mount")
	}

	broker.trackWorkspaceRoots(&request, -1)

	_, err = os.Stat(workspace)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace left after final session: %v", err)
	}

	_, err = os.Stat(snapshot)
	if err != nil {
		t.Fatalf("lost existing snapshot: %v", err)
	}
}
