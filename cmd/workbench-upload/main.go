// Command workbench-upload writes a file with the user's source credential.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tym83/cozyai/internal/workbench/connectors"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	cancel()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(os.Stderr, "file upload failed; inspect source audit before retrying")
		os.Exit(1)
	}
}

func readFile(name string, limit int64, forbidden os.FileMode) ([]byte, error) {
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, connectors.ErrUpload
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit || info.Mode().Perm()&forbidden != 0 {
		return nil, connectors.ErrUpload
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit || len(data) == 0 {
		return nil, connectors.ErrUpload
	}
	return data, nil
}

func decodeFile(name string, out any) error {
	data, err := readFile(name, 16<<10, 0o077)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(out) != nil {
		return connectors.ErrUpload
	}
	var extra any
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return connectors.ErrUpload
	}
	return nil
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("workbench-upload", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "Provider landing-prefix configuration (0600 JSON)")
	credentialPath := flags.String("credentials", "", "Your scoped S3 credential (0600 JSON)")
	filePath := flags.String("file", "", "Document to upload (PDF, DOCX, HTML, Markdown; at most 16 MiB)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintln(out, "Usage: workbench-upload --config landing.json --credentials session.json --file document.pdf")
			return flag.ErrHelp
		}
		return connectors.ErrUpload
	}
	if flags.NArg() != 0 || *configPath == "" || *credentialPath == "" || *filePath == "" {
		return connectors.ErrUpload
	}
	var config connectors.UploadConfig
	var credential connectors.Credential
	if decodeFile(*configPath, &config) != nil || decodeFile(*credentialPath, &credential) != nil {
		return connectors.ErrUpload
	}
	data, err := readFile(*filePath, connectors.MaxSourceBytes, 0)
	if err != nil {
		return err
	}
	receipt, err := connectors.Upload(ctx, config, credential, strings.TrimPrefix(strings.ToLower(filepath.Ext(*filePath)), "."), data, nil)
	if err != nil {
		return connectors.ErrUpload
	}
	if json.NewEncoder(out).Encode(receipt) != nil {
		return connectors.ErrUpload
	}
	return nil
}
