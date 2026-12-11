// cairnctl is the admin tool: database migrations, accounts and logins.
// Accounts and logins can only be created or changed here, never in the web UI.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/term"

	"cairn/internal/accounts"
	"cairn/internal/backup"
	"cairn/internal/config"
	"cairn/internal/db"
	"cairn/internal/intakes"
	"cairn/internal/migrations"
	"cairn/internal/partitions"
)

const usage = `usage: cairnctl [-config config.toml] <command>

database:
  migrate up                          apply all pending migrations
  migrate down                        roll back the most recent migration
  migrate status                      list migrations and whether they're applied
  migrate up-to <version>             apply migrations up to a version (for restoring
                                        an older backup)

accounts (a company or team; owns all data):
  account list
  account add <name>
  account del <name> [--purge]        --purge also deletes everything it owns

logins (a person; belongs to one account):
  login list [--account <name>]
  login add <email> --account <name>  prompts for a password
  login passwd <email>                set a new password; logs out its sessions
  login del <email>

intakes (a port logs arrive on; a running cairn-receiver picks up changes):
  intake list [--account <name>]
  intake add <name> --account <name> --listen udp/5514
             [--keep-months N] [--group <group>] [--no-auto-add]
                                      --keep-months: one of intakes.retention_months
                                        (default: the longest)
                                      --group: new systems join it (created if missing)
                                      --no-auto-add: drop logs from unknown systems
  intake del <udp/5514>               stored logs stay until they expire

log storage:
  partitions list                     monthly partitions, sizes and drop dates
  partitions maintain                 create upcoming / drop expired partitions now
                                      (cairn-receiver also does this hourly)

settings backups (accounts, logins, systems, groups, intakes, searches,
alerts; not logs), to the bucket in [backup]:
  backup now                          back up immediately
  backup list                         the backups in the bucket
  backup status                       the last scheduled backup's outcome
  restore <name|latest|file>          load a backup into an empty database: a name
                                        from "backup list", "latest", or a local
                                        .json.gz file

other:
  gen-key                             print a random webapp.session_key

login add/passwd accept --password-stdin to read the password from stdin.
`

func main() {
	configPath := flag.String("config", "config.toml", "path to config file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if err := run(*configPath, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

// opts separates positional arguments from --flags, which may come in any
// order. Value flags accept "--name value" or "--name=value".
type opts struct {
	pos  []string
	vals map[string]string
	bool map[string]bool
}

var valueFlags = map[string]bool{"account": true, "listen": true, "keep-months": true, "group": true}
var boolFlags = map[string]bool{"purge": true, "password-stdin": true, "no-auto-add": true}

func parseOpts(args []string) (opts, error) {
	o := opts{vals: map[string]string{}, bool: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			o.pos = append(o.pos, args[i])
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		switch {
		case boolFlags[name] && !hasVal:
			o.bool[name] = true
		case valueFlags[name]:
			if !hasVal {
				if i+1 >= len(args) {
					return o, fmt.Errorf("--%s needs a value", name)
				}
				i++
				val = args[i]
			}
			o.vals[name] = val
		default:
			return o, fmt.Errorf("unknown option %s", args[i])
		}
	}
	return o, nil
}

func run(configPath string, args []string) error {
	if len(args) == 0 {
		return usageExit()
	}
	if args[0] == "gen-key" {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return err
		}
		fmt.Println(base64.StdEncoding.EncodeToString(k))
		return nil
	}
	if len(args) < 2 {
		return usageExit()
	}
	o, err := parseOpts(args[2:])
	if err != nil {
		return err
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, cfg.Database.DSN())
	if err != nil {
		return err
	}
	defer pool.Close()
	store := accounts.NewStore(pool)

	err = errUsage
	switch args[0] + " " + args[1] {
	case "migrate up-to":
		if len(o.pos) == 1 {
			var v int64
			if v, err = strconv.ParseInt(o.pos[0], 10, 64); err != nil {
				return fmt.Errorf("migrate up-to: %q isn't a version number", o.pos[0])
			}
			sqlDB := db.SQL(pool)
			defer sqlDB.Close()
			err = migrations.UpTo(ctx, sqlDB, v, os.Stdout)
		}
	case "backup now", "backup list", "backup status", "restore " + args[1]:
		err = backupCommand(ctx, pool, cfg.Backup, args[0], args[1])
	case "migrate up", "migrate down", "migrate status":
		sqlDB := db.SQL(pool)
		defer sqlDB.Close()
		switch args[1] {
		case "up":
			err = migrations.Up(ctx, sqlDB, os.Stdout)
		case "down":
			err = migrations.Down(ctx, sqlDB)
		case "status":
			err = migrations.Status(ctx, sqlDB)
		}
	case "account list":
		err = accountList(ctx, store)
	case "account add":
		if len(o.pos) == 1 {
			var a *accounts.Account
			if a, err = store.CreateAccount(ctx, o.pos[0]); err == nil {
				fmt.Printf("created account %q\n", a.Name)
			}
		}
	case "account del":
		if len(o.pos) == 1 {
			if err = store.DeleteAccount(ctx, o.pos[0], o.bool["purge"]); err == nil {
				fmt.Printf("deleted account %q\n", o.pos[0])
			} else if errors.Is(err, accounts.ErrAccountInUse) {
				err = fmt.Errorf("%w; use --purge to delete it and everything it owns", err)
			}
		}
	case "login list":
		err = loginList(ctx, store, o.vals["account"])
	case "login add":
		if len(o.pos) == 1 && o.vals["account"] != "" {
			var pw string
			if pw, err = readPassword(o.bool["password-stdin"]); err == nil {
				var l *accounts.Login
				if l, err = store.CreateLogin(ctx, o.vals["account"], o.pos[0], pw); err == nil {
					fmt.Printf("created login %s in account %q\n", l.Email, l.AccountName)
				}
			}
		}
	case "login passwd":
		if len(o.pos) == 1 {
			var pw string
			if pw, err = readPassword(o.bool["password-stdin"]); err == nil {
				if err = store.SetPassword(ctx, o.pos[0], pw); err == nil {
					fmt.Println("password changed; existing sessions logged out")
				}
			}
		}
	case "login del":
		if len(o.pos) == 1 {
			if err = store.DeleteLogin(ctx, o.pos[0]); err == nil {
				fmt.Println("deleted login", accounts.NormalizeEmail(o.pos[0]))
			}
		}
	}
	if errors.Is(err, errUsage) {
		err = intakeAndPartitionCommands(ctx, pool, cfg.Intakes, args[0]+" "+args[1], o)
	}
	if errors.Is(err, errUsage) {
		return usageExit()
	}
	return err
}

func usageExit() error {
	flag.Usage()
	os.Exit(2)
	return nil
}

func accountList(ctx context.Context, store *accounts.Store) error {
	list, err := store.ListAccounts(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLOGINS\tSYSTEMS\tGROUPS\tINTAKES\tCREATED")
	for _, a := range list {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%s\n", a.Name, a.Logins, a.Systems, a.Groups, a.Intakes,
			a.CreatedAt.Local().Format("2006-01-02"))
	}
	return tw.Flush()
}

func loginList(ctx context.Context, store *accounts.Store, account string) error {
	list, err := store.ListLogins(ctx, account)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "EMAIL\tACCOUNT\tCREATED")
	for _, l := range list {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", l.Email, l.AccountName, l.CreatedAt.Local().Format("2006-01-02"))
	}
	return tw.Flush()
}

func readPassword(fromStdin bool) (string, error) {
	if fromStdin {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("stdin is not a terminal; use --password-stdin")
	}
	fmt.Fprint(os.Stderr, "Password: ")
	p1, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Confirm:  ")
	p2, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(p1) != string(p2) {
		return "", errors.New("passwords don't match")
	}
	return string(p1), nil
}

func intakeAndPartitionCommands(ctx context.Context, pool *pgxpool.Pool, retention config.Intakes, cmd string, o opts) error {
	store := intakes.NewStore(pool)
	switch cmd {
	case "intake list":
		list, err := store.List(ctx, o.vals["account"])
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "LISTEN\tNAME\tACCOUNT\tGROUP\tAUTO-ADD\tKEEP")
		for _, i := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%d months\n", i.Listen(), i.Name, i.AccountName, i.GroupName, i.AutoAdd, i.KeepMonths)
		}
		return tw.Flush()
	case "intake add":
		if len(o.pos) != 1 || o.vals["account"] == "" || o.vals["listen"] == "" {
			return errUsage
		}
		keep := retention.Longest()
		if v := o.vals["keep-months"]; v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || !retention.Offers(n) {
				return fmt.Errorf("--keep-months must be one of intakes.retention_months in the config: %v", retention.RetentionMonths)
			}
			keep = n
		}
		i, err := store.Create(ctx, intakes.NewIntake{
			AccountName: o.vals["account"], Name: o.pos[0], Listen: o.vals["listen"],
			AutoAdd: !o.bool["no-auto-add"], KeepMonths: keep, GroupName: o.vals["group"],
		})
		if err != nil {
			return err
		}
		fmt.Printf("created intake %q on %s for account %q\n",
			i.Name, i.Listen(), i.AccountName)
		return nil
	case "intake del":
		if len(o.pos) != 1 {
			return errUsage
		}
		if err := store.Delete(ctx, o.pos[0]); err != nil {
			return err
		}
		fmt.Printf("deleted intake %s; its stored logs stay until they expire\n", o.pos[0])
		return nil
	case "partitions list":
		leaves, err := partitions.NewManager(pool).List(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PARTITION\tMONTH\tKEEP\tSIZE\tROWS (EST.)\tDROPPED ON")
		unlisted := false
		var total int64
		for _, l := range leaves {
			rows := "-"
			if l.Rows >= 0 {
				rows = strconv.FormatInt(l.Rows, 10)
			}
			keep := fmt.Sprintf("%d months", l.Keep)
			if !retention.Offers(l.Keep) {
				keep += " *"
				unlisted = true
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", l.Name, l.Month.Format("2006-01"), keep,
				humanBytes(l.Bytes), rows, l.ExpiresAt.Format("2006-01-02"))
			total += l.Bytes
		}
		fmt.Fprintf(tw, "\t\t\t%s total\t\t\n", humanBytes(total))
		if err := tw.Flush(); err != nil {
			return err
		}
		if unlisted {
			fmt.Printf("\n* not in intakes.retention_months (%v); still expires as shown\n", retention.RetentionMonths)
		}
		return nil
	case "partitions maintain":
		res, err := partitions.NewManager(pool).Maintain(ctx, time.Now())
		if err != nil {
			return err
		}
		for _, t := range res.Created {
			fmt.Println("created", t)
		}
		for _, t := range res.Dropped {
			fmt.Println("dropped", t)
		}
		if len(res.Created)+len(res.Dropped) == 0 {
			fmt.Println("nothing to do")
		}
		return nil
	}
	return errUsage
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func backupCommand(ctx context.Context, pool *pgxpool.Pool, bk config.Backup, cmd, arg string) error {
	if cmd == "backup" && arg == "status" {
		st, err := backup.GetStatus(ctx, pool)
		if err != nil {
			return err
		}
		if !bk.Enabled() {
			fmt.Println("Settings backups are off: set [backup] bucket in the config.")
		}
		when := func(t *time.Time) string {
			if t == nil {
				return "never"
			}
			return t.Local().Format("2006-01-02 15:04:05 MST")
		}
		fmt.Printf("last backup:  %s", when(st.LastSuccess))
		if st.LastObject != "" {
			fmt.Printf("  %s (%s)", st.LastObject, humanBytes(st.LastSize))
		}
		fmt.Println()
		if st.LastError != "" {
			fmt.Printf("last failure: %s  %s\n", when(st.LastErrorAt), st.LastError)
		}
		return nil
	}

	var bucket *backup.S3
	if bk.Enabled() {
		var err error
		if bucket, err = backup.NewS3(bk); err != nil {
			return err
		}
	}
	needBucket := func() error {
		if bucket == nil {
			return errors.New("no bucket: set [backup] bucket, endpoint and keys in the config")
		}
		return nil
	}
	switch {
	case cmd == "backup" && arg == "now":
		if err := needBucket(); err != nil {
			return err
		}
		name, size, err := backup.NewRunner(pool, bucket, bk.Prefix, bk.Every()).Now(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("uploaded %s (%s)\n", name, humanBytes(int64(size)))
		return nil

	case cmd == "backup" && arg == "list":
		if err := needBucket(); err != nil {
			return err
		}
		objs, err := bucket.List(ctx, bk.Prefix)
		if err != nil {
			return err
		}
		for _, o := range objs {
			fmt.Printf("%-70s %10s\n", o.Name, humanBytes(o.Size))
		}
		fmt.Printf("%d backups under %s in %s\n", len(objs), bk.Prefix, bk.Bucket)
		return nil

	case cmd == "restore":
		var data []byte
		var err error
		from := arg
		if _, statErr := os.Stat(arg); statErr == nil {
			data, err = os.ReadFile(arg)
		} else {
			if err := needBucket(); err != nil {
				return fmt.Errorf("%q isn't a local file, and %w", arg, err)
			}
			if arg == "latest" {
				if from, err = backup.Latest(ctx, bucket, bk.Prefix); err != nil {
					return err
				}
				if from == "" {
					return fmt.Errorf("no backups under %s in %s", bk.Prefix, bk.Bucket)
				}
			}
			data, err = bucket.Get(ctx, from)
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", from, err)
		}
		f, err := backup.Decode(data)
		if err != nil {
			return err
		}
		if err := backup.Restore(ctx, pool, f); err != nil {
			return err
		}
		rows, _ := f.Rows()
		fmt.Printf("restored %s, taken %s:\n", from, f.Created.Local().Format("2006-01-02 15:04:05 MST"))
		for _, t := range backup.Tables {
			fmt.Printf("  %-15s %d\n", t, rows[t])
		}
		fmt.Println("Logs aren't part of settings backups. Start cairn-receiver and cairn-webapp; logs arrive as before.")
		return nil
	}
	return errUsage
}
