package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"strings"

	"github.com/michaelmadell/pxe-netdeploy/internal/datalock"
	"github.com/michaelmadell/pxe-netdeploy/internal/secrets"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbhost"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

const smbUsage = `usage:
  netdeployd smb create -data <dir> -name <displayName> -share <shareName> -path <sharePath> -user <username> -host <ip-or-host> [-password-stdin | -generate-password]`

// smbCommand: offline root CLI helper for configuring a Linux Samba share
// and registering it in netdeployd's database (ADR 0030, ADR 0037).
func smbCommand(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return errors.New(smbUsage)
	}
	return smbCreate(args[1:])
}

func smbCreate(args []string) error {
	fs := flag.NewFlagSet("smb create", flag.ContinueOnError)
	dataDir := fs.String("data", "./data", "data directory")
	name := fs.String("name", "", "display name for the SMB target (required)")
	shareName := fs.String("share", "netdeploy-images", "Samba share name")
	sharePath := fs.String("path", "/srv/netdeploy-share", "local directory path for the share (must be outside -data)")
	user := fs.String("user", "netdeploy-smb", "dedicated read-only Samba username")
	host := fs.String("host", "", "host IP address or hostname clients connect to (required)")
	serviceUser := fs.String("service-user", "netdeploy", "Linux user that runs netdeployd")
	passwordStdin := fs.Bool("password-stdin", false, "read the SMB share password from stdin")
	generatePassword := fs.Bool("generate-password", false, "generate a random SMB share password")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return errors.New("smb create: -name is required")
	}
	if strings.TrimSpace(*host) == "" {
		return errors.New("smb create: -host is required")
	}
	if *passwordStdin && *generatePassword {
		return errors.New("smb create: -password-stdin and -generate-password cannot both be set")
	}

	var pw string
	switch {
	case *generatePassword:
		var err error
		pw, err = generateRandomPassword(24)
		if err != nil {
			return fmt.Errorf("smb create: generate password: %w", err)
		}
	case *passwordStdin:
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("smb create: read password from stdin: %w", err)
		}
		pw = strings.TrimRight(line, "\r\n")
	default:
		p, err := askSecret("", "SMB share password", true, minPassword)
		if err != nil {
			return err
		}
		pw = string(p)
	}
	if len([]rune(pw)) < minPassword {
		return fmt.Errorf("smb create: password must be at least %d characters", minPassword)
	}

	lock, err := datalock.Acquire(*dataDir)
	if err != nil {
		return fmt.Errorf("%w (stop the server first)", err)
	}
	// Restore ownership after lock.Release() runs (LIFO) on all exit paths,
	// including errors, so root-owned lock/DB/key files are never left behind.
	defer func() {
		if err := smbhost.PreserveDataDirOwnership(*dataDir); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not restore data directory ownership: %v\n", err)
		}
	}()
	defer lock.Release()

	ctx := context.Background()
	targetName := strings.TrimSpace(*name)
	st, err := store.Open(ctx, *dataDir, store.Options{})
	if err != nil {
		return err
	}
	defer st.Close()
	if err := checkSmbTargetNameAvailable(ctx, st, targetName); err != nil {
		return err
	}

	res, err := smbhost.CreateLinuxSamba(ctx, smbhost.LinuxCreateRequest{
		DataDir:     *dataDir,
		ShareName:   *shareName,
		LocalPath:   *sharePath,
		HostAddress: *host,
		Username:    *user,
		Password:    pw,
		ServiceUser: *serviceUser,
	})
	if err != nil {
		return err
	}

	target, err := recordManagedSmbTarget(ctx, st, *dataDir, targetName, *user, pw, res)
	if err != nil {
		return err
	}

	fmt.Printf("Created managed SMB target %q (%s)\n", target.Name, target.ID)
	fmt.Printf("  UNC path:   %s\n", target.UNCPath)
	fmt.Printf("  Local path: %s\n", res.LocalPath)
	if *generatePassword {
		fmt.Println("  Password:   generated and stored in netdeployd's encrypted secrets store")
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	fmt.Println("Restart the netdeploy service to begin using this SMB target.")
	return nil
}

func checkSmbTargetNameAvailable(ctx context.Context, st *store.Store, name string) error {
	existing, err := st.ListSmbTargets(ctx)
	if err != nil {
		return fmt.Errorf("smb create: check existing SMB targets: %w", err)
	}
	for _, t := range existing {
		if t.Name == name {
			return fmt.Errorf("smb create: an SMB target named %q already exists", name)
		}
	}
	return nil
}

func recordManagedSmbTarget(ctx context.Context, st *store.Store, dataDir, name, username, password string, res smbhost.CreateResult) (store.SmbTarget, error) {
	vault := secrets.NewVault(st, secrets.NewKeys(dataDir))
	hint := username
	sec, err := vault.Create(
		ctx,
		fmt.Sprintf("SMB: %s", name),
		"Managed SMB share read-only credential",
		"share-credential",
		secrets.Credential{Username: username, Password: password}.Encode(),
		&hint,
	)
	if err != nil {
		return store.SmbTarget{}, fmt.Errorf("smb create: store share credential: %w", err)
	}

	localPath := res.LocalPath
	credID := sec.ID
	target, err := st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:               name,
		UNCPath:            res.UNCPath,
		LocalPath:          &localPath,
		CredentialSecretID: &credID,
		Managed:            true,
	})
	if err != nil {
		_ = st.DeleteSecret(ctx, sec.ID)
		return store.SmbTarget{}, fmt.Errorf("smb create: create SMB target: %w", err)
	}
	return target, nil
}

func generateRandomPassword(length int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789!@#$%^&*-_"
	max := big.NewInt(int64(len(alphabet)))
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}
