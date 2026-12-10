package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/identity"
	"golang.org/x/term"
)

func bootstrapTokenPath(cfg config.Config, configPath string) string {
	if cfg.Database.Driver == config.DatabasePostgres {
		installation := sha256.Sum256([]byte(configPath))
		return filepath.Join(filepath.Dir(cfg.Security.KeyFile), fmt.Sprintf("bootstrap-%x.token", installation[:16]))
	}
	return filepath.Join(filepath.Dir(cfg.Database.Path), "bootstrap.token")
}

func terminalPasswordReader(stdin io.Reader) func() (string, error) {
	return func() (password string, err error) {
		file, ok := stdin.(*os.File)
		if !ok || !term.IsTerminal(int(file.Fd())) {
			return "", fmt.Errorf("password entry requires an interactive terminal")
		}
		fd := int(file.Fd())
		state, err := term.MakeRaw(fd)
		if err != nil {
			return "", fmt.Errorf("prepare hidden password input: %w", err)
		}
		defer func() {
			if restoreErr := term.Restore(fd, state); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore terminal: %w", restoreErr))
			}
		}()

		// In raw mode Ctrl+C is input, so the read can return and restore
		// terminal echo without waiting for Enter or an OS signal.
		var input []byte
		defer func() { clear(input[:cap(input)]) }()
		var next [1]byte
		for {
			if _, err := io.ReadFull(file, next[:]); err != nil {
				return "", fmt.Errorf("read password from terminal: %w", err)
			}
			switch next[0] {
			case '\r', '\n':
				return string(input), nil
			case 3:
				return "", fmt.Errorf("password entry interrupted")
			case 4:
				return "", io.EOF
			case 21: // Ctrl+U
				clear(input)
				input = input[:0]
			case 23: // Ctrl+W
				word := bytes.TrimRightFunc(input, unicode.IsSpace)
				start := 0
				if lastSpace := bytes.LastIndexFunc(word, unicode.IsSpace); lastSpace >= 0 {
					_, size := utf8.DecodeRune(word[lastSpace:])
					start = lastSpace + size
				}
				clear(input[start:])
				input = input[:start]
			case '\b', 127:
				if len(input) > 0 {
					_, size := utf8.DecodeLastRune(input)
					input = input[:len(input)-size]
				}
			default:
				input = append(input, next[0])
			}
		}
	}
}

func runOperator(parent context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, readPassword func() (string, error)) (err error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(stdout, "Usage: nucleus operator enroll --config PATH [--email EMAIL]")
		fmt.Fprintln(stdout, "       nucleus operator add --config PATH --role operator|auditor [--email EMAIL]")
		return nil
	}
	command := args[0]
	if command != "enroll" && command != "add" {
		return fmt.Errorf("operator requires the enroll or add command")
	}
	flags := flag.NewFlagSet("operator "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", defaultConfigFile, "path to nucleus TOML configuration")
	email := flags.String("email", "", "email address for the new platform account")
	var customRole *string
	if command == "add" {
		customRole = flags.String("role", "", "platform role for the new account (operator or auditor)")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("operator %s does not take positional arguments", command)
	}
	role := identity.PlatformRoleOperator
	if customRole != nil {
		role = identity.PlatformRole(*customRole)
		if !role.Valid() {
			return fmt.Errorf("operator add requires --role operator or --role auditor")
		}
	}
	path, err := resolveConfigPath(*configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		return err
	}
	defer func() { err = databaseCommandError("operator "+command, cfg.Database.Driver, err) }()

	prompt := operatorPrompt{input: bufio.NewReader(stdin), output: stderr, readPassword: readPassword}
	var actorEmail, actorPassword string
	if command == "add" {
		actorEmail, err = prompt.email("Acting operator email")
		if err != nil {
			return err
		}
		actorPassword, err = prompt.password("Acting operator password")
		if err != nil {
			return err
		}
	}
	if *email == "" {
		*email, err = prompt.email("New account email")
		if err != nil {
			return err
		}
	}
	normalizedEmail, err := auth.NormalizeEmail(*email)
	if err != nil {
		return err
	}
	newPassword, err := prompt.password("New account password")
	if err != nil {
		return err
	}
	confirmation, err := prompt.password("Confirm new account password")
	if err != nil {
		return err
	}
	if newPassword != confirmation {
		return fmt.Errorf("password confirmation does not match")
	}

	lock, err := core.LockSQLiteDatabase(cfg.Database)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	ctx, cancel := context.WithTimeout(parent, operationTimeout)
	defer cancel()
	if cfg.Database.Driver == config.DatabaseSQLite {
		if _, err := os.Stat(cfg.Database.Path); err != nil {
			return fmt.Errorf("inspect database: %w", err)
		}
	}
	db, err := core.OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.CheckMigrations(ctx); err != nil {
		return fmt.Errorf("check database migrations: %w", err)
	}
	passwords, err := auth.NewDefaultPasswordManager(1)
	if err != nil {
		return err
	}
	repositoryDB := db.Repositories()
	service, err := auth.NewService(repositoryDB, passwords)
	if err != nil {
		return err
	}

	if command == "enroll" {
		tokenPath := bootstrapTokenPath(cfg, path)
		rawToken, err := bootstrap.ReadEnrollmentToken(ctx, repositoryDB, tokenPath)
		if err != nil {
			return err
		}
		if _, err := service.EnrollOperator(ctx, rawToken, normalizedEmail, newPassword); err != nil {
			return err
		}
		// The database closes enrollment even if the local file cannot be removed.
		_ = os.Remove(tokenPath)
		fmt.Fprintln(stdout, "operator enroll: ok. Run nucleus serve when ready.")
		return nil
	}

	credentials, err := service.AuthenticateOperator(ctx, actorEmail, actorPassword)
	if err != nil {
		return err
	}
	defer func() {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(parent), operationTimeout)
		defer cancel()
		err = errors.Join(err, service.LogoutAccess(revokeCtx, "", credentials.AccessToken))
	}()
	authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		return err
	}
	if _, err := service.AddOperator(ctx, authenticated, role, normalizedEmail, newPassword); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "operator add: ok. The new %s can sign in using its email and password.\n", role)
	return nil
}

type operatorPrompt struct {
	input        *bufio.Reader
	output       io.Writer
	readPassword func() (string, error)
}

func (p operatorPrompt) email(label string) (string, error) {
	fmt.Fprintf(p.output, "%s: ", label)
	line, err := p.input.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read account email: %w", err)
	}
	return auth.NormalizeEmail(strings.TrimRight(line, "\r\n"))
}

func (p operatorPrompt) password(label string) (string, error) {
	fmt.Fprintf(p.output, "%s: ", label)
	password, err := p.readPassword()
	fmt.Fprintln(p.output)
	return password, err
}
