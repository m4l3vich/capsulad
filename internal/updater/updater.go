// Package updater coordinates official core updates across CLI and web processes.
package updater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/bootrestart"
	"capsulad/internal/firstparty"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type Status struct {
	State     string    `json:"state"`
	Version   string    `json:"version,omitempty"`
	Error     string    `json:"error,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

func Identity(ctx context.Context, conn *grpc.ClientConn, dataDir string) (string, string, error) {
	if conn == nil {
		return "", "", errors.New("daemon connection unavailable")
	}
	info, err := frameworkv1.NewDeviceServiceClient(conn).GetInfo(ctx, &frameworkv1.GetInfoRequest{})
	if err != nil {
		return "", "", fmt.Errorf("read running daemon identity: %w", err)
	}
	var platform string
	switch info.GetTargetPlatform() {
	case frameworkv1.TargetPlatform_CAPSULA_MINI_ROCKCHIP_STOCK:
		platform = "mini-rockchip-stock"
	case frameworkv1.TargetPlatform_FAT_ROCKCHIP_STOCK:
		platform = "fat-rockchip-stock"
	case frameworkv1.TargetPlatform_CAPSULA_MINI_AMLOGIC_STOCK:
		platform = "mini-amlogic-stock"
	case frameworkv1.TargetPlatform_CAPSULA_MINI_AMLOGIC_ALPINE:
		platform = "mini-amlogic-alpine"
	default:
		return "", "", errors.New("updates require a supported managed board")
	}
	if err := bootrestart.Eligible(dataDir, bootrestart.InitScriptForPlatform(platform)); err != nil {
		return "", "", fmt.Errorf("managed service eligibility: %w", err)
	}
	if _, err := firstparty.CompareVersions(info.GetDaemonVersion(), info.GetDaemonVersion()); err != nil {
		return "", "", fmt.Errorf("running daemon version is not a release version: %w", err)
	}
	return platform, info.GetDaemonVersion(), nil
}

func Dial(socket string) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///capsulad", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}))
}

func Check(ctx context.Context, conn *grpc.ClientConn, dataDir string) (firstparty.CoreOffer, error) {
	platform, current, err := Identity(ctx, conn, dataDir)
	if err != nil {
		return firstparty.CoreOffer{}, err
	}
	return firstparty.NewClient().Core(ctx, platform, current)
}

func statusPath(dir string) string { return filepath.Join(dir, "update-status.json") }
func Store(dir string, s Status) error {
	s.UpdatedAt = time.Now().UTC()
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".update-status-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(name, statusPath(dir))
}
func ReadStatus(dir string) (Status, error) {
	b, err := os.ReadFile(statusPath(dir))
	if os.IsNotExist(err) {
		return Status{State: "idle"}, nil
	}
	if err != nil {
		return Status{}, err
	}
	var s Status
	if err := json.Unmarshal(b, &s); err != nil {
		return Status{}, err
	}
	if s.State == "starting" || s.State == "downloading" || s.State == "deploying" {
		f, err := lock(dir)
		if err == nil {
			defer f.Close()
			// Re-read under the lock: the worker may have completed since the first read.
			b, err = os.ReadFile(statusPath(dir))
			if err != nil {
				return Status{}, err
			}
			if err = json.Unmarshal(b, &s); err != nil {
				return Status{}, err
			}
			if s.State == "starting" || s.State == "downloading" || s.State == "deploying" {
				s.State = "failed"
				s.Error = "update worker stopped before reporting a result; inspect update.log and verify the running installation"
				if err := Store(dir, s); err != nil {
					return Status{}, err
				}
			}
		} else if !errors.Is(err, ErrBusy) {
			return Status{}, err
		}
	}
	return s, nil
}

// Start reserves the cross-process slot before returning acceptance. The copied
// helper inherits the lock, so replacing the installed CLI does not pin it.
func Start(dir, socket, version string) (Status, error) {
	if _, err := firstparty.CompareVersions(version, version); err != nil {
		return Status{}, fmt.Errorf("invalid requested version: %w", err)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Status{}, err
	}
	f, err := lock(dir)
	if err != nil {
		return Status{}, err
	}
	defer f.Close()
	tmp, err := os.MkdirTemp("/tmp", "capsulad-update-")
	if err != nil {
		return Status{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			os.RemoveAll(tmp)
		}
	}()
	if err := checkStaging(tmp, dir); err != nil {
		return Status{}, err
	}
	src, err := os.Open(filepath.Join(dir, "capsulad-cli"))
	if err != nil {
		return Status{}, fmt.Errorf("open installed CLI: %w", err)
	}
	defer src.Close()
	helper := filepath.Join(tmp, "capsulad-cli")
	dst, err := os.OpenFile(helper, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return Status{}, err
	}
	_, err = io.Copy(dst, src)
	if e := dst.Close(); err == nil {
		err = e
	}
	if err != nil {
		return Status{}, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "update.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return Status{}, err
	}
	defer log.Close()
	s := Status{State: "starting", Version: version}
	if err := Store(dir, s); err != nil {
		return Status{}, err
	}
	cmd := exec.Command(helper, "-data-dir", dir, "-socket", socket, "update-worker", version, tmp)
	cmd.ExtraFiles = []*os.File{f}
	cmd.Stdout = log
	cmd.Stderr = log
	detach(cmd)
	if err := cmd.Start(); err != nil {
		s.State = "failed"
		s.Error = fmt.Sprintf("start update worker: %v", err)
		_ = Store(dir, s)
		return Status{}, err
	}
	cleanup = false
	go cmd.Wait()
	s.UpdatedAt = time.Now().UTC()
	return s, nil
}
