package smbhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateCreateRequestRejectsDataDirAndBadNames(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	sibling := filepath.Join(base, "netdeploy-share")

	valid := CreateRequest{
		DataDir:     dataDir,
		ShareName:   "netdeploy-images",
		LocalPath:   sibling,
		HostAddress: "10.77.0.1",
		Username:    "netdeploy-smb",
		Password:    "Sup3rSecret!",
	}
	if err := validateCreateRequest(valid); err != nil {
		t.Fatalf("expected valid request to pass, got: %v", err)
	}

	cases := []struct {
		name string
		mod  func(*CreateRequest)
	}{
		{
			name: "localPath equals dataDir",
			mod:  func(r *CreateRequest) { r.LocalPath = dataDir },
		},
		{
			name: "localPath inside dataDir",
			mod:  func(r *CreateRequest) { r.LocalPath = filepath.Join(dataDir, "share") },
		},
		{
			name: "localPath parent of dataDir",
			mod:  func(r *CreateRequest) { r.LocalPath = base },
		},
		{
			name: "empty localPath",
			mod:  func(r *CreateRequest) { r.LocalPath = "" },
		},
		{
			name: "invalid shareName with spaces",
			mod:  func(r *CreateRequest) { r.ShareName = "bad share" },
		},
		{
			name: "invalid shareName with slash",
			mod:  func(r *CreateRequest) { r.ShareName = "bad/share" },
		},
		{
			name: "empty shareName",
			mod:  func(r *CreateRequest) { r.ShareName = "" },
		},
		{
			name: "invalid username with semicolon",
			mod:  func(r *CreateRequest) { r.Username = "user;rm" },
		},
		{
			name: "empty username",
			mod:  func(r *CreateRequest) { r.Username = "" },
		},
		{
			name: "password shorter than 8 chars",
			mod:  func(r *CreateRequest) { r.Password = "short7!" },
		},
		{
			name: "password contains LF",
			mod:  func(r *CreateRequest) { r.Password = "Sup3rSecret!\nExtra" },
		},
		{
			name: "password contains CR",
			mod:  func(r *CreateRequest) { r.Password = "Sup3rSecret!\rExtra" },
		},
		{
			name: "localPath contains LF",
			mod:  func(r *CreateRequest) { r.LocalPath = sibling + "\ninjected" },
		},
		{
			name: "localPath contains CR",
			mod:  func(r *CreateRequest) { r.LocalPath = sibling + "\rinjected" },
		},
		{
			name: "relative localPath",
			mod:  func(r *CreateRequest) { r.LocalPath = "relative/share" },
		},
		{
			name: "empty hostAddress",
			mod:  func(r *CreateRequest) { r.HostAddress = "" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := valid
			tc.mod(&req)
			if err := validateCreateRequest(req); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestAutoCreateErrorRedactsPassword(t *testing.T) {
	secret := "MyVerySecretP@ssw0rd!"
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	shareDir := filepath.Join(base, "share")

	leakingRunner := func(ctx context.Context, req cmdRequest) (string, string, error) {
		// Verify the plaintext password is never passed in CLI arguments.
		for _, arg := range req.Args {
			if strings.Contains(arg, secret) {
				t.Errorf("command %s received plaintext password in CLI args", req.Name)
			}
		}
		return "", "simulated stderr echoing " + secret, errors.New("command failed with " + secret)
	}

	t.Run("windows autoCreateWithRunner", func(t *testing.T) {
		_, err := autoCreateWithRunner(context.Background(), CreateRequest{
			DataDir:     dataDir,
			ShareName:   "netdeploy-images",
			LocalPath:   shareDir,
			HostAddress: "10.77.0.1",
			Username:    "netdeploy-smb",
			Password:    secret,
		}, leakingRunner, nil)
		if err == nil {
			t.Fatal("expected error from failing runner, got nil")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked plaintext password: %v", err)
		}
	})

	t.Run("linux createLinuxSambaWithRunner", func(t *testing.T) {
		_, err := createLinuxSambaWithRunner(context.Background(), LinuxCreateRequest{
			DataDir:     dataDir,
			ShareName:   "netdeploy-images",
			LocalPath:   shareDir,
			HostAddress: "10.77.0.1",
			Username:    "netdeploy-smb",
			Password:    secret,
			ServiceUser: "netdeploy",
		}, leakingRunner, linuxPaths{
			sambaIncludePath: filepath.Join(base, "netdeploy.conf"),
			sambaMainPath:    filepath.Join(base, "smb.conf"),
			systemdDropIn:    filepath.Join(base, "smb-share.conf"),
		})
		if err == nil {
			t.Fatal("expected error from failing runner, got nil")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked plaintext password: %v", err)
		}
	})
}

func TestLinuxSambaConfigRendering(t *testing.T) {
	shareCfg := RenderSambaShareConfig("netdeploy-images", "/srv/netdeploy-share", "netdeploy-smb")
	for _, want := range []string{
		"[netdeploy-images]",
		"read only = yes",
		"guest ok = no",
		"valid users = netdeploy-smb",
		"force user = netdeploy-smb",
		"path = /srv/netdeploy-share",
	} {
		if !strings.Contains(shareCfg, want) {
			t.Errorf("RenderSambaShareConfig missing %q in:\n%s", want, shareCfg)
		}
	}

	dropIn := RenderSystemdDropIn("/srv/netdeploy-share")
	if !strings.Contains(dropIn, "ReadWritePaths=/srv/netdeploy-share") {
		t.Errorf("RenderSystemdDropIn missing ReadWritePaths in:\n%s", dropIn)
	}
}

func TestAutoCreateHappyPathAndPublicNetworkWarning(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	shareDir := filepath.Join(base, "netdeploy-share")
	secret := "Str0ngP@ssword!"

	hostAddrs := []HostAddress{
		{Address: "10.77.0.1", InterfaceName: "Ethernet", NetworkCategory: "public"},
	}

	t.Run("warns when public and SetInterfacePrivate is false", func(t *testing.T) {
		var calls []cmdRequest
		runner := func(ctx context.Context, req cmdRequest) (string, string, error) {
			for _, arg := range req.Args {
				if strings.Contains(arg, secret) {
					t.Errorf("plaintext password leaked into args of %s", req.Name)
				}
			}
			calls = append(calls, req)
			return "", "", nil
		}
		res, err := autoCreateWithRunner(context.Background(), CreateRequest{
			DataDir:             dataDir,
			ShareName:           "netdeploy-images",
			LocalPath:           shareDir + string(filepath.Separator),
			HostAddress:         "10.77.0.1",
			Username:            "netdeploy-smb",
			Password:            secret,
			SetInterfacePrivate: false,
		}, runner, hostAddrs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.LocalPath != filepath.Clean(shareDir) {
			t.Fatalf("LocalPath = %q, want cleaned %q", res.LocalPath, filepath.Clean(shareDir))
		}
		if res.UNCPath != `\\10.77.0.1\netdeploy-images` {
			t.Fatalf("unexpected UNCPath: %q", res.UNCPath)
		}
		if len(res.Warnings) == 0 {
			t.Fatal("expected warning for public network interface, got none")
		}
		if len(calls) != 4 {
			t.Fatalf("expected 4 commands (user, icacls, share, firewall), got %d", len(calls))
		}
		if calls[0].Stdin != secret+"\n" {
			t.Fatal("expected password passed via stdin to user script")
		}
		fwCmd := strings.Join(calls[3].Args, " ")
		if !strings.Contains(fwCmd, `^(Domain|Private)(,\s*(Domain|Private))*$`) {
			t.Fatalf("firewall script must match only Domain/Private profiles (not Any/Public), got:\n%s", fwCmd)
		}
		if strings.Contains(fwCmd, "-notlike") {
			t.Fatalf("firewall script must not use -notlike (which permits Profile=Any), got:\n%s", fwCmd)
		}
	})

	t.Run("switches to private when SetInterfacePrivate is true", func(t *testing.T) {
		var calls []cmdRequest
		runner := func(ctx context.Context, req cmdRequest) (string, string, error) {
			calls = append(calls, req)
			return "", "", nil
		}
		res, err := autoCreateWithRunner(context.Background(), CreateRequest{
			DataDir:             dataDir,
			ShareName:           "netdeploy-images",
			LocalPath:           shareDir,
			HostAddress:         "10.77.0.1",
			Username:            "netdeploy-smb",
			Password:            secret,
			SetInterfacePrivate: true,
		}, runner, hostAddrs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("expected no warnings when switching to Private, got: %v", res.Warnings)
		}
		if len(calls) != 5 {
			t.Fatalf("expected 5 commands (including Set-NetConnectionProfile), got %d", len(calls))
		}
		if !strings.Contains(strings.Join(calls[4].Args, " "), "Set-NetConnectionProfile") {
			t.Fatalf("expected Set-NetConnectionProfile command, got: %v", calls[4].Args)
		}
	})
}

func TestCreateLinuxSambaHappyPath(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	shareDir := filepath.Join(base, "netdeploy-share")
	secret := "LinuxS@mbaPass1!"

	paths := linuxPaths{
		sambaIncludePath: filepath.Join(base, "etc", "samba", "netdeploy.conf"),
		sambaMainPath:    filepath.Join(base, "etc", "samba", "smb.conf"),
		systemdDropIn:    filepath.Join(base, "etc", "systemd", "system", "netdeploy.service.d", "smb-share.conf"),
	}
	if err := os.MkdirAll(filepath.Dir(paths.sambaMainPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.sambaMainPath, []byte("[global]\n   workgroup = WORKGROUP\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var calls []cmdRequest
	runner := func(ctx context.Context, req cmdRequest) (string, string, error) {
		for _, arg := range req.Args {
			if strings.Contains(arg, secret) {
				t.Errorf("plaintext password leaked into args of %s", req.Name)
			}
		}
		calls = append(calls, req)
		if req.Name == "id" {
			return "", "no such user", errors.New("exit status 1")
		}
		return "", "", nil
	}

	res, err := createLinuxSambaWithRunner(context.Background(), LinuxCreateRequest{
		DataDir:     dataDir,
		ShareName:   "netdeploy-images",
		LocalPath:   shareDir,
		HostAddress: "10.77.0.1",
		Username:    "netdeploy-smb",
		Password:    secret,
		ServiceUser: "netdeploy",
	}, runner, paths)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.UNCPath != `\\10.77.0.1\netdeploy-images` {
		t.Fatalf("unexpected UNCPath: %q", res.UNCPath)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", res.Warnings)
	}

	incBytes, err := os.ReadFile(paths.sambaIncludePath)
	if err != nil {
		t.Fatalf("read samba include: %v", err)
	}
	if !strings.Contains(string(incBytes), "valid users = netdeploy-smb") {
		t.Errorf("unexpected samba include content:\n%s", string(incBytes))
	}

	mainBytes, err := os.ReadFile(paths.sambaMainPath)
	if err != nil {
		t.Fatalf("read smb.conf: %v", err)
	}
	if !strings.Contains(string(mainBytes), "include = "+paths.sambaIncludePath) {
		t.Errorf("smb.conf missing include directive:\n%s", string(mainBytes))
	}

	dropInBytes, err := os.ReadFile(paths.systemdDropIn)
	if err != nil {
		t.Fatalf("read systemd drop-in: %v", err)
	}
	if !strings.Contains(string(dropInBytes), "ReadWritePaths="+shareDir) {
		t.Errorf("systemd drop-in missing ReadWritePaths:\n%s", string(dropInBytes))
	}

	sawSmbPasswdStdin := false
	for _, c := range calls {
		if c.Name == "smbpasswd" && len(c.Args) >= 2 && c.Args[0] == "-a" && c.Args[1] == "-s" {
			if c.Stdin == secret+"\n"+secret+"\n" {
				sawSmbPasswdStdin = true
			}
		}
	}
	if !sawSmbPasswdStdin {
		t.Fatal("expected smbpasswd -a -s to receive password twice via stdin")
	}
}
