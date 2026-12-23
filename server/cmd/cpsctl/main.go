// Command cpsctl administers a running Cloud Print Service over its HTTP API.
//
//	cpsctl token issue  --client-id wms --role client --ttl 720h --note "pilot"
//	cpsctl token list
//	cpsctl token rotate tok_1_abc
//	cpsctl token revoke tok_1_abc
//	cpsctl printers
//	cpsctl status
//	cpsctl test wh1-pack-03
//
// Credentials come from flags or the environment:
//
//	CPSCTL_URL, CPSCTL_ADMIN_KEY, CPSCTL_TOKEN (for read-only commands)
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "token":
		err = tokenCmd(args)
	case "agent":
		err = agentCmd(args)
	case "discover":
		err = discoverCmd(args)
	case "printers":
		err = printersCmd(args)
	case "status":
		err = statusCmd(args)
	case "support":
		err = supportCmd(args)
	case "test":
		err = testCmd(args)
	case "enable":
		err = setEnabledCmd(true, args)
	case "disable":
		err = setEnabledCmd(false, args)
	case "diag":
		err = diagCmd(args)
	case "calibrate":
		err = maintenanceCmd("calibrate", args)
	case "label-top":
		err = maintenanceCmd("label_top", args)
	case "left-shift":
		err = maintenanceCmd("left_shift", args)
	case "help", "-h", "--help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cpsctl — administer Cloud Print Service

Commands:
  token issue   --client-id <id> [--role client|admin] [--ttl 720h|never] [--note ...]
  token list    [--client-id <id>]
  token rotate  <token-id>
  token revoke  <token-id>
  agent enroll  [--id pc7] [--site wh1] [--ttl 24h]      one-time token for an edge agent
  agent list                                          enrolled agents and health
  agent revoke   <agent-id>                             drop an agent and its printers
  discover list                                        discovered-but-not-adopted devices
  discover adopt  <device-key> --printer-id wh1-pack-04 --site wh1
  discover dismiss <device-key>
  printers                       list the fleet with status
  enable    <printer-id>         enable a printer to accept jobs
  disable   <printer-id>         disable a printer (rejects new jobs with 409)
  diag      <printer-id>         ask the printer how it is set up; flag mismatches
  calibrate <printer-id>         re-measure the label gap (~JC; feeds a few labels)
  label-top <printer-id> <dots>  shift printing down (+) or up (-), saved on the printer
  left-shift <printer-id> <dots> shift printing left (+) or right (-), saved on the printer
  status                         service health
  support [--metrics]            print redacted diagnostics JSON for bug reports
  test <printer-id>              print a test label

Common flags:
  --url <base>       default $CPSCTL_URL or http://localhost:8080
  --key <secret>     admin credential, default $CPSCTL_ADMIN_KEY
`)
}

// ---------------------------------------------------------------- plumbing

type client struct {
	base    string
	key     string
	http    *http.Client
	flagURL *string
	flagKey *string
}

// newClient registers the common --url/--key flags; call resolve() after Parse.
func newClient(fs *flag.FlagSet) *client {
	return &client{
		http:    &http.Client{Timeout: 30 * time.Second},
		flagURL: fs.String("url", env("CPSCTL_URL", "http://localhost:8080"), "service base URL"),
		flagKey: fs.String("key", env("CPSCTL_ADMIN_KEY", ""), "admin credential (or $CPSCTL_ADMIN_KEY)"),
	}
}

// resolve applies flag values after parsing.
func (c *client) resolve() {
	if c.flagURL != nil && *c.flagURL != "" {
		c.base = strings.TrimRight(*c.flagURL, "/")
	}
	if c.flagKey != nil {
		c.key = *c.flagKey
	}
}

func (c *client) do(method, path string, body any) (map[string]any, error) {
	if c.key == "" {
		c.key = os.Getenv("CPSCTL_ADMIN_KEY")
	}
	if c.key == "" {
		c.key = os.Getenv("CPSCTL_TOKEN")
	}
	if c.key == "" {
		return nil, fmt.Errorf("no credential: pass --key or set CPSCTL_ADMIN_KEY (or CPSCTL_TOKEN)")
	}
	return c.doRaw(method, path, body, true)
}

func (c *client) doPublic(method, path string, body any) (map[string]any, error) {
	return c.doRaw(method, path, body, false)
}

func (c *client) doRaw(method, path string, body any, withAuth bool) (map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	if withAuth && c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if resp.StatusCode >= 400 {
		if e, ok := out["error"].(map[string]any); ok {
			return out, fmt.Errorf("%s: %v", e["code"], e["message"])
		}
		return out, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return out, nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ---------------------------------------------------------------- commands

func tokenCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cpsctl token issue|list|rotate|revoke ...")
	}
	sub := args[0]
	fs := flag.NewFlagSet("token "+sub, flag.ExitOnError)
	c := newClient(fs)

	// All flags must exist before Parse; each subcommand uses the subset it needs.
	clientID := fs.String("client-id", "", "business system identity, e.g. wms")
	role := fs.String("role", "client", "client|admin")
	ttl := fs.String("ttl", "", "lifetime, e.g. 720h or 90d (default: service default)")
	note := fs.String("note", "", "free-form note, e.g. ticket id")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	c.resolve()

	switch sub {
	case "issue":
		if *clientID == "" {
			return fmt.Errorf("--client-id is required")
		}
		body := map[string]any{"client_id": *clientID, "role": *role, "note": *note}
		if *ttl != "" {
			body["ttl"] = *ttl
		}
		out, err := c.do("POST", "/api/v1/admin/tokens", body)
		if err != nil {
			return err
		}
		secret, _ := out["token"].(string)
		fmt.Printf("token issued\n")
		fmt.Printf("  id          %v\n", out["id"])
		fmt.Printf("  client      %v (%v)\n", out["client_id"], out["role"])
		fmt.Printf("  expires     %v\n", out["expires_at"])
		fmt.Printf("  prefix      %v\n", out["prefix"])
		fmt.Printf("\n  SECRET (shown once): %s\n\n", secret)
		fmt.Printf("  Hand this to the integration team, then purge it from every log.\n")
		return nil

	case "list":
		q := url.Values{}
		if *clientID != "" {
			q.Set("client_id", *clientID)
		}
		path := "/api/v1/admin/tokens"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		out, err := c.do("GET", path, nil)
		if err != nil {
			return err
		}
		items, _ := out["items"].([]any)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tCLIENT\tROLE\tPREFIX\tEXPIRES\tSTATUS\tAPI REQUESTS\tPRINT JOBS")
		for _, it := range items {
			m := it.(map[string]any)
			status := "active"
			if m["revoked_at"] != nil {
				status = "revoked"
			} else if exp, ok := m["expires_at"].(string); ok && exp != "" {
				if t, err := time.Parse(time.RFC3339, exp); err == nil && time.Now().After(t) {
					status = "expired"
				}
			}
			exp := "never"
			if v, ok := m["expires_at"].(string); ok && v != "" {
				exp = v[:min(19, len(v))]
			}
			jobs := "-"
			if n := m["print_jobs"]; n != nil && m["kind"] != "agent-bootstrap" {
				action := "submitted"
				if m["kind"] == "agent" {
					action = "authorized"
				}
				jobs = fmt.Sprintf("%v %s", n, action)
			}
			fmt.Fprintf(w, "%v\t%v\t%v\t%v\t%v\t%v\t%v\t%s\n",
				m["id"], m["client_id"], m["role"], m["prefix"], exp, status, m["uses"], jobs)
		}
		_ = w.Flush()
		fmt.Printf("\n%d token(s), %v active\n", len(items), out["active"])
		return nil

	case "rotate", "revoke":
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: cpsctl token %s <token-id>", sub)
		}
		id := fs.Arg(0)
		if sub == "rotate" {
			out, err := c.do("POST", "/api/v1/admin/tokens/"+id+"/rotate", nil)
			if err != nil {
				return err
			}
			fmt.Printf("rotated %s -> %v\n", id, out["id"])
			fmt.Printf("  new SECRET (shown once): %v\n", out["token"])
			return nil
		}
		out, err := c.do("DELETE", "/api/v1/admin/tokens/"+id, nil)
		if err != nil {
			return err
		}
		fmt.Printf("revoked %v (client %v)\n", out["id"], out["client_id"])
		return nil
	}
	return fmt.Errorf("unknown token subcommand %q", sub)
}

func agentCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cpsctl agent enroll|list|revoke ...")
	}
	sub := args[0]
	fs := flag.NewFlagSet("agent "+sub, flag.ExitOnError)
	c := newClient(fs)
	agentID := fs.String("id", "", "agent id (default: chosen on the agent)")
	site := fs.String("site", "", "site this agent belongs to, e.g. wh1")
	ttl := fs.String("ttl", "", "one-time token lifetime (default: server enrollment TTL)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	c.resolve()

	switch sub {
	case "enroll":
		body := map[string]any{}
		if *agentID != "" {
			body["agent_id"] = *agentID
		}
		if *site != "" {
			body["site"] = *site
		}
		if *ttl != "" {
			body["ttl"] = *ttl
		}
		out, err := c.do("POST", "/api/v1/admin/agents/enroll", body)
		if err != nil {
			return err
		}
		secret, _ := out["token"].(string)
		fmt.Printf("Enrollment token issued at %v\n\n", c.base)
		fmt.Printf("  one-time token (shown once): %s\n\n", secret)
		fmt.Printf("  On the packing PC:\n")
		fmt.Printf("    cps-agent -setup -server %q", c.base)
		if *agentID != "" {
			fmt.Printf(" -id %q", *agentID)
		}
		if *site != "" {
			fmt.Printf(" -site %q", *site)
		}
		fmt.Println()
		fmt.Printf("\n  It stops working once the agent has enrolled.\n")
		return nil

	case "list":
		out, err := c.do("GET", "/api/v1/agents", nil)
		if err != nil {
			return err
		}
		items, _ := out["items"].([]any)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "AGENT\tSITE\tHOST\tOS\tVERSION\tADDRESS\tPRINTERS\tLAST SEEN")
		for _, it := range items {
			m := it.(map[string]any)
			pn := 0
			if l, ok := m["printers"].([]any); ok {
				pn = len(l)
			}
			fmt.Fprintf(w, "%v\t%v\t%v\t%v\t%v\t%v\t%v\t%v\n",
				m["id"], m["site"], m["hostname"], m["os"], m["version"], m["agent_addr"],
				pn, ago(fmt.Sprint(m["last_seen"])))
		}
		_ = w.Flush()
		fmt.Printf("\n%v agent(s), %v healthy (last 60s)\n", out["count"], out["healthy"])
		return nil

	case "revoke":
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: cpsctl agent revoke <agent-id>")
		}
		id := fs.Arg(0)
		out, err := c.do("DELETE", "/api/v1/agents/"+id, nil)
		if err != nil {
			return err
		}
		fmt.Printf("revoked %v; %d printer(s) removed from the fleet\n",
			out["agent"], len(toSlice(out["printers_removed"])))
		return nil
	}
	return fmt.Errorf("unknown agent subcommand %q", sub)
}

func discoverCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cpsctl discover list|adopt|dismiss ...")
	}
	sub := args[0]
	fs := flag.NewFlagSet("discover "+sub, flag.ExitOnError)
	c := newClient(fs)
	printerID := fs.String("printer-id", "", "id for the adopted printer, e.g. wh1-pack-04")
	site := fs.String("site", "", "site for the adopted printer")
	name := fs.String("name", "", "display name")
	var leadingKey string
	parseArgs := args[1:]
	if (sub == "adopt" || sub == "dismiss") && len(parseArgs) > 0 && !strings.HasPrefix(parseArgs[0], "-") {
		leadingKey = parseArgs[0]
		parseArgs = parseArgs[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	c.resolve()
	deviceKey := leadingKey
	if deviceKey == "" && fs.NArg() > 0 {
		deviceKey = fs.Arg(0)
	}

	switch sub {
	case "list":
		out, err := c.do("GET", "/api/v1/admin/discovery/candidates", nil)
		if err != nil {
			return err
		}
		items, _ := out["items"].([]any)
		if len(items) == 0 {
			fmt.Println("no candidates: nothing discovered that is not already a printer")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "DEVICE KEY\tSOURCE\tMODEL\tADDRESS\tLAST SEEN")
		for _, it := range items {
			m := it.(map[string]any)
			addr := "-"
			if h, ok := m["host"].(string); ok && h != "" {
				addr = fmt.Sprintf("%v:%v", h, m["port"])
			}
			fmt.Fprintf(w, "%v\t%v\t%v\t%v\t%v\n",
				m["device_key"], m["source"], m["model"], addr, ago(fmt.Sprint(m["last_seen"])))
		}
		_ = w.Flush()
		return nil

	case "adopt":
		if deviceKey == "" || *printerID == "" {
			return fmt.Errorf("usage: cpsctl discover adopt <device-key> --printer-id <id>")
		}
		body := map[string]any{"printer_id": *printerID, "site": *site, "name": *name}
		out, err := c.do("POST", "/api/v1/admin/discovery/candidates/"+deviceKey+"/adopt", body)
		if err != nil {
			return err
		}
		fmt.Printf("adopted %s as %v — it is now dispatchable\n", deviceKey, out["printer_id"])
		return nil

	case "dismiss":
		if deviceKey == "" {
			return fmt.Errorf("usage: cpsctl discover dismiss <device-key>")
		}
		if _, err := c.do("POST", "/api/v1/admin/discovery/candidates/"+deviceKey+"/dismiss", map[string]any{}); err != nil {
			return err
		}
		fmt.Printf("dismissed %s\n", deviceKey)
		return nil
	}
	return fmt.Errorf("unknown discover subcommand %q", sub)
}

func toSlice(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}

func ago(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
}

func printersCmd(args []string) error {
	fs := flag.NewFlagSet("printers", flag.ExitOnError)
	c := newClient(fs)
	usable := fs.Bool("usable", false, "only show printers that cannot be used")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	path := "/api/v1/printers/status"
	if *usable {
		path = "/api/v1/printers?usable=false"
	}
	out, err := c.do("GET", path, nil)
	if err != nil {
		return err
	}
	items, _ := out["items"].([]any)
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "PRINTER\tSITE\tMODEL\tUSABLE\tQUEUE\tSTATE\tLAST JOB")
	for _, it := range items {
		m := it.(map[string]any)
		st := m["status"].(map[string]any)
		last := "-"
		if lj, ok := st["last_job"].(map[string]any); ok {
			last = fmt.Sprintf("%v/%v", lj["state"], trunc(fmt.Sprint(lj["job_id"]), 12))
		}
		fmt.Fprintf(w, "%v\t%v\t%v\t%v\t%v\t%v\t%v\n",
			m["printer_id"], m["site"], m["model"], m["usable"], m["queue_depth"], st["state"], last)
	}
	_ = w.Flush()
	return nil
}

func statusCmd(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	c := newClient(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	out, err := c.doPublic("GET", "/readyz", nil)
	if err != nil {
		fmt.Println("not ready:", err)
		return err
	}
	fmt.Printf("service ready, %v printer(s) registered\n", out["printers"])
	return nil
}

func supportCmd(args []string) error {
	fs := flag.NewFlagSet("support", flag.ExitOnError)
	c := newClient(fs)
	includeMetrics := fs.Bool("metrics", false, "include Prometheus metrics text in output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	path := "/api/v1/admin/debug/summary"
	if *includeMetrics {
		path += "?include_metrics=1"
	}
	out, err := c.do("GET", path, nil)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func testCmd(args []string) error {
	fs := flag.NewFlagSet("test", flag.ExitOnError)
	c := newClient(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: cpsctl test <printer-id>")
	}
	out, err := c.do("POST", "/api/v1/printers/"+fs.Arg(0)+"/test", nil)
	if err != nil {
		return err
	}
	fmt.Printf("test label queued: job %v on %v (%v)\n", out["job_id"], out["printer_id"], out["state"])
	return nil
}

func setEnabledCmd(enabled bool, args []string) error {
	verb := "disable"
	if enabled {
		verb = "enable"
	}
	fs := flag.NewFlagSet(verb, flag.ExitOnError)
	c := newClient(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: cpsctl %s <printer-id>", verb)
	}
	id := fs.Arg(0)
	out, err := c.do("PATCH", "/api/v1/printers/"+url.PathEscape(id), map[string]any{"enabled": enabled})
	if err != nil {
		return err
	}
	state := ""
	if st, ok := out["status"].(map[string]any); ok {
		state = fmt.Sprint(st["state"])
	}
	fmt.Printf("%s: enabled=%v state=%s\n", id, out["enabled"], state)
	return nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func diagCmd(args []string) error {
	fs := flag.NewFlagSet("diag", flag.ExitOnError)
	c := newClient(fs)
	raw := fs.Bool("raw", false, "also print the printer's raw configuration dump")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: cpsctl diag <printer-id>")
	}
	out, err := c.do("GET", "/api/v1/printers/"+fs.Arg(0)+"/diagnostics", nil)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	row := func(k string, v any) {
		if v != nil && fmt.Sprint(v) != "" {
			fmt.Fprintf(w, "%s\t%v\n", k, v)
		}
	}
	if id, ok := out["identity"].(map[string]any); ok {
		row("model", id["model"])
		row("firmware", id["firmware"])
	}
	if st, ok := out["status"].(map[string]any); ok {
		row("state", fmt.Sprintf("%v (%v)", st["state"], st["detail"]))
	}
	if cfg, ok := out["config"].(map[string]any); ok {
		row("resolution", fmt.Sprintf("%v dpi (%v dots/mm)", cfg["dpi"], cfg["dpmm"]))
		row("print width", fmt.Sprintf("%v mm (%v dots)", cfg["print_width_mm"], cfg["print_width_dots"]))
		row("label pitch", fmt.Sprintf("%v mm (%v dots, label + gap)", cfg["label_length_mm"], cfg["label_length_dots"]))
		row("label top", fmt.Sprintf("%v dots (+ moves print down)", cfg["label_top_dots"]))
		row("left shift", fmt.Sprintf("%v dots (+ moves print left)", cfg["left_position_dots"]))
		row("media", cfg["media_type"])
		row("method", cfg["print_method"])
		row("mode", cfg["print_mode"])
		row("darkness", cfg["darkness"])
		row("speed", cfg["print_speed"])
		row("language", cfg["language"])
		row("head usage", cfg["head_usage"])
	}
	if d, ok := out["declared"].(map[string]any); ok {
		decl := "no paper size"
		if d["paper_size"] != nil {
			decl = fmt.Sprintf("%v (%v x %v mm)", d["paper_size"], d["media_width_mm"], d["media_height_mm"])
		}
		if d["dpi"] != nil {
			decl += fmt.Sprintf(", %v dpi", d["dpi"])
		}
		row("declared", decl)
	}
	_ = w.Flush()
	if errs, ok := out["errors"].(map[string]any); ok {
		for k, v := range errs {
			fmt.Printf("query %s failed: %v\n", k, v)
		}
	}
	ws, _ := out["warnings"].([]any)
	if len(ws) == 0 {
		fmt.Println("\nno warnings: the printer matches its declared setup")
	} else {
		fmt.Println("\nwarnings:")
		for _, it := range ws {
			m := it.(map[string]any)
			fmt.Printf("  [%v] %v\n", m["code"], m["message"])
		}
	}
	if *raw {
		fmt.Println("\n" + strings.Trim(fmt.Sprint(out["raw_config"]), "\x02\x03"))
	}
	return nil
}

func maintenanceCmd(action string, args []string) error {
	fs := flag.NewFlagSet(action, flag.ExitOnError)
	c := newClient(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	body := map[string]any{"action": action}
	switch {
	case (action == "label_top" || action == "left_shift") && fs.NArg() == 2:
		dots, err := strconv.Atoi(fs.Arg(1))
		if err != nil {
			return fmt.Errorf("dots must be a number: %w", err)
		}
		body["dots"] = dots
	case action == "label_top":
		return fmt.Errorf("usage: cpsctl label-top <printer-id> <dots>")
	case action == "left_shift":
		return fmt.Errorf("usage: cpsctl left-shift <printer-id> <dots>")
	case fs.NArg() != 1:
		return fmt.Errorf("usage: cpsctl calibrate <printer-id>")
	}
	out, err := c.do("POST", "/api/v1/printers/"+fs.Arg(0)+"/maintenance", body)
	if err != nil {
		return err
	}
	fmt.Printf("sent %v to %v: %v\n", out["sent"], out["printer_id"], out["note"])
	return nil
}
