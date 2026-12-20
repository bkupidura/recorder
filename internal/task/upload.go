package task

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var (
	errorBackoffSecond = 2
	sftpRootDirectory  = "data"

	// mocks for tests.
	ioCopy = io.Copy
)

type Upload struct {
	Prefix        string
	RecordingDate string
	FileName      string
	FilePath      string
	NoError       int
	LastError     time.Time
}

type UploadResult struct {
	Prefix        string
	RecordingDate string
	FileName      string
	FilePath      string
	NoError       int
	LastError     time.Time
}

func (r *Upload) retry(ctx context.Context, chResult chan interface{}, onlyRetry bool) {
	result := &UploadResult{
		Prefix:        r.Prefix,
		RecordingDate: r.RecordingDate,
		FileName:      r.FileName,
		FilePath:      r.FilePath,
		NoError:       r.NoError,
		LastError:     r.LastError,
	}
	if !onlyRetry && r.NoError < ctx.Value("maxError").(int)-1 {
		result.NoError++
		result.LastError = timeNow()
	}

	chResult <- result
}

func (r *Upload) Do(ctx context.Context, chResult chan interface{}) error {
	if time.Since(r.LastError) < time.Duration(r.NoError)*time.Duration(errorBackoffSecond)*time.Second {
		time.Sleep(2 * time.Second)
		r.retry(ctx, chResult, true)
		return nil
	}

	sshKey, err := readSSHAuthKey(ctx.Value("sshKey").(string))
	if err != nil {
		log.Printf("unable to read ssh private key: %v", err)
		r.retry(ctx, chResult, false)
		return err
	}

	sshConfig := &ssh.ClientConfig{
		User: ctx.Value("sshUser").(string),
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(sshKey),
		},
		HostKeyCallback: ctx.Value("sshHostKeyCallback").(ssh.HostKeyCallback),
		Timeout:         time.Duration(ctx.Value("timeout").(int)) * time.Second,
	}
	sshClient, err := ssh.Dial("tcp", ctx.Value("sshServer").(string), sshConfig)
	if err != nil {
		log.Printf("unable to connect to ssh server: %v", err)
		r.retry(ctx, chResult, false)
		return err
	}
	defer sshClient.Close()

	now := timeNow()
	dirPath := filepath.Join(sftpRootDirectory, r.Prefix, r.RecordingDate)
	if err := sftpUpload(sshClient, r.FilePath, dirPath, r.FileName); err != nil {
		log.Printf("unable to upload %s: %v", r.FileName, err)
		r.retry(ctx, chResult, false)
		return err
	}
	log.Printf("uploaded %s (errors:%d; took:%.2fs)", r.FileName, r.NoError, time.Since(now).Seconds())

	return nil
}

// PinHostKeyCallback trusts first ssh host key it sees and rejects any other key afterwards.
// Pinned key lives in memory only, it is re-learned after restart.
func PinHostKeyCallback() ssh.HostKeyCallback {
	var mu sync.Mutex
	var pinned ssh.PublicKey
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		mu.Lock()
		defer mu.Unlock()
		if pinned == nil {
			pinned = key
			log.Printf("pinned ssh host key for %s: %s", hostname, ssh.FingerprintSHA256(key))
			return nil
		}
		if !bytes.Equal(pinned.Marshal(), key.Marshal()) {
			return fmt.Errorf("ssh host key mismatch for %s: got %s, pinned %s", hostname, ssh.FingerprintSHA256(key), ssh.FingerprintSHA256(pinned))
		}
		return nil
	}
}

func readSSHAuthKey(keyName string) (ssh.Signer, error) {
	key, err := os.ReadFile(keyName)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, err
	}
	return signer, nil
}

func sftpUpload(sshClient *ssh.Client, localFile, remoteDir, remoteFile string) error {
	sftpClient, err := sftp.NewClient(sshClient)
	if err != nil {
		return err
	}
	defer sftpClient.Close()

	// Create dirs in format data/prefix/date/
	err = sftpClient.MkdirAll(remoteDir)
	if err != nil {
		return err
	}

	// data/prefix/date/07:36:36.178-cam1-001-003.mp4
	remotePath := filepath.Join(remoteDir, remoteFile)
	dstFile, err := sftpClient.Create(remotePath)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	srcFile, err := os.Open(localFile)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	_, err = ioCopy(dstFile, srcFile)
	if err != nil {
		return err
	}

	return nil
}
