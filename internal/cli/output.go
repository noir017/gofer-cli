package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/noir017/gofer-cli/internal/client"
	"github.com/noir017/gofer-cli/internal/model"
)

const (
	dateTimeFormat = "2006-01-02 15:04"
	fetchWorkers   = 4
	lookupLimit    = 200
)

// searchMessages runs the search and reads every hit, at most fetchWorkers at
// a time, keeping the order the server returned. Trash is dropped unless
// --folder asked for it, and every row is given its folder name. The second
// result is how many rows the server returned before trash was dropped.
func (a *App) searchMessages(ctx context.Context, f filterFlags) ([]model.Message, int, error) {
	api, err := a.connect()
	if err != nil {
		return nil, 0, err
	}
	limit := f.limitOrDefault()
	opts, folders, err := a.prepareSearch(ctx, api, f, fetchLimit(limit))
	if err != nil {
		return nil, 0, err
	}
	refs, err := api.Search(ctx, opts)
	if err != nil {
		return nil, 0, err
	}
	searched := len(refs)
	if len(opts.FolderIDs) == 0 {
		refs = withoutTrash(refs, folders)
	}
	if len(refs) > limit {
		refs = refs[:limit]
	}
	msgs, err := a.fetchAll(ctx, api, refs)
	if err != nil {
		return nil, searched, err
	}
	names := folderNames(folders)
	for i := range msgs {
		msgs[i].Folder = names[msgs[i].FolderID]
	}
	return msgs, searched, nil
}

// fetchAll reads every ref and drops the ones that fail, with a line on
// stderr: one unreadable message must not hide the rest of the listing.
func (a *App) fetchAll(ctx context.Context, api API, refs []model.MessageRef) ([]model.Message, error) {
	msgs := make([]model.Message, len(refs))
	errs := make([]error, len(refs))
	workers := fetchWorkers
	if len(refs) < workers {
		workers = len(refs)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				m, _, err := a.fetchMessage(ctx, api, refs[n])
				if err != nil {
					errs[n] = err
					continue
				}
				msgs[n] = *m
			}
		}()
	}
	for i := range refs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	out := make([]model.Message, 0, len(refs))
	var firstErr error
	for i := range refs {
		if errs[i] != nil {
			_, _ = fmt.Fprintf(a.Stderr, "gofer-cli: skipping message %s: %v\n", refs[i].ID, errs[i])
			if firstErr == nil {
				firstErr = errs[i]
			}
			continue
		}
		out = append(out, msgs[i])
	}
	if len(out) == 0 && firstErr != nil {
		// Nothing could be shown: report the failure instead of an empty
		// listing that looks like a search without hits.
		return nil, firstErr
	}
	return out, nil
}

func (a *App) fetchMessage(ctx context.Context, api API, ref model.MessageRef) (*model.Message, []byte, error) {
	raw, err := api.Source(ctx, ref.ID)
	if err != nil {
		return nil, nil, err
	}
	m, err := a.Parse(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("parse message %s: %w", ref.ID, err)
	}
	m.ID = ref.ID
	m.Thread = ref.Thread
	if m.Account == "" {
		m.Account = ref.Account
	}
	if m.FolderID == "" {
		m.FolderID = ref.FolderID
	}
	return m, raw, nil
}

func (a *App) resolveAccount(ctx context.Context, api API, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	accounts, err := api.Accounts(ctx)
	if err != nil {
		return "", err
	}
	for _, acc := range accounts {
		if acc.ID == ref || strings.EqualFold(acc.Email, ref) {
			return acc.ID, nil
		}
	}
	forwards, err := a.resolveForwards()
	if err != nil {
		return "", err
	}
	if target, ok := lookupForward(forwards, ref); ok {
		for _, acc := range accounts {
			if acc.ID == target || strings.EqualFold(acc.Email, target) {
				return acc.ID, nil
			}
		}
		return "", fmt.Errorf("%w: account %s (forwarded to %s)", model.ErrNotFound, ref, target)
	}
	return "", fmt.Errorf("%w: account %s", model.ErrNotFound, ref)
}

// lookupForward resolves ref against forwards by exact address first, then by
// wildcard domain ("*@domain") for catch-all mailboxes.
func lookupForward(forwards map[string]string, ref string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(ref))
	if target, ok := forwards[key]; ok {
		return target, true
	}
	if at := strings.LastIndexByte(key, '@'); at > 0 && at < len(key)-1 {
		if target, ok := forwards["*"+key[at:]]; ok {
			return target, true
		}
	}
	return "", false
}

// accountForIDs returns the account the messages belong to. It is empty when
// no id is found; it fails when the ids span more than one account, because a
// move takes a single folder id.
func (a *App) accountForIDs(ctx context.Context, api API, ids []string) (string, error) {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	refs, err := api.Search(ctx, client.SearchOptions{Limit: lookupLimit})
	if err != nil {
		return "", err
	}
	account := ""
	for _, ref := range refs {
		if !want[ref.ID] || ref.Account == "" {
			continue
		}
		if account == "" {
			account = ref.Account
			continue
		}
		if account != ref.Account {
			return "", errors.New("messages belong to different accounts; move one account at a time")
		}
	}
	return account, nil
}

func (a *App) writeList(msgs []model.Message) error {
	if a.flags.json {
		rows, err := listJSON(msgs)
		if err != nil {
			return err
		}
		return a.writeJSON(rows)
	}
	for i := range msgs {
		m := &msgs[i]
		folder := m.Folder
		if folder == "" {
			folder = m.FolderID
		}
		_, _ = fmt.Fprintf(a.Stdout, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			m.ID,
			oneLine(m.Account),
			oneLine(folder),
			a.displayTime(m.Date),
			oneLine(firstAddress(m.From)),
			oneLine(formatAddresses(m.To)),
			oneLine(m.Subject),
		)
	}
	return nil
}

// displayTime shows a date the way a mail client does, in the reader's zone.
// Gofer stamps its own outgoing mail in UTC, and a bare "07:38" for a message
// that arrived at 15:38 reads as the wrong time.
func (a *App) displayTime(t time.Time) string {
	return t.In(a.location()).Format(dateTimeFormat)
}

// location is where the CLI reads and shows dates: the configured zone, or
// the machine's own when none is set.
func (a *App) location() *time.Location {
	if a.Location != nil {
		return a.Location
	}
	return time.Local
}

// listJSON drops Text and HTML: a listing only needs the headers.
func listJSON(msgs []model.Message) ([]map[string]any, error) {
	rows := make([]map[string]any, 0, len(msgs))
	for i := range msgs {
		raw, err := json.Marshal(msgs[i])
		if err != nil {
			return nil, err
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			return nil, err
		}
		delete(row, "text")
		delete(row, "html")
		rows = append(rows, row)
	}
	return rows, nil
}

func (a *App) writeMessage(m *model.Message) error {
	w := a.Stdout
	_, _ = fmt.Fprintf(w, "ID: %s\n", cleanText(m.ID))
	folder := m.Folder
	if folder == "" {
		folder = m.FolderID
	}
	if folder != "" {
		_, _ = fmt.Fprintf(w, "Folder: %s\n", cleanText(folder))
	}
	if s := formatAddresses(m.From); s != "" {
		_, _ = fmt.Fprintf(w, "From: %s\n", s)
	}
	if s := formatAddresses(m.To); s != "" {
		_, _ = fmt.Fprintf(w, "To: %s\n", s)
	}
	if s := formatAddresses(m.Cc); s != "" {
		_, _ = fmt.Fprintf(w, "Cc: %s\n", s)
	}
	if !m.Date.IsZero() {
		_, _ = fmt.Fprintf(w, "Date: %s\n", a.displayTime(m.Date))
	}
	_, _ = fmt.Fprintf(w, "Subject: %s\n", cleanText(m.Subject))
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprint(w, strings.TrimRight(cleanText(m.Text), "\r\n"))
	_, _ = fmt.Fprintln(w)
	if len(m.Attachments) > 0 {
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, "Attachments:")
		for _, att := range m.Attachments {
			_, _ = fmt.Fprintf(w, "  %d\t%s\t%s\t%d\n", att.Index, cleanText(att.Filename), cleanText(att.ContentType), att.Size)
		}
	}
	return nil
}

// printRef writes one message by reference. --raw goes to stdout exactly as
// received, without parsing. names maps folder ids to names; when the
// message's folder is still unknown (read by id) the server is asked.
func (a *App) printRef(ctx context.Context, api API, ref model.MessageRef, raw, html bool, names map[string]string) error {
	if raw {
		src, err := api.Source(ctx, ref.ID)
		if err != nil {
			return err
		}
		_, err = a.Stdout.Write(src)
		return err
	}
	m, _, err := a.fetchMessage(ctx, api, ref)
	if err != nil {
		return err
	}
	a.nameFolder(ctx, api, m, names)
	return a.printMessage(m, html)
}

// nameFolder fills in the folder id and name of a message. A read by id has
// no folder id: the Move dialog reports both, so no folder listing is needed.
func (a *App) nameFolder(ctx context.Context, api API, m *model.Message, names map[string]string) {
	if m.FolderID == "" {
		folder, err := api.MessageFolder(ctx, m.ID)
		if err != nil {
			_, _ = fmt.Fprintf(a.Stderr, "gofer-cli: cannot tell the folder of message %s: %v\n", m.ID, err)
			return
		}
		m.FolderID, m.Folder = folder.ID, folder.Name
		return
	}
	m.Folder = names[m.FolderID]
}

// printMessage writes a parsed message the way read and latest do.
func (a *App) printMessage(m *model.Message, html bool) error {
	if html {
		if m.HTML == "" {
			return fmt.Errorf("message %s has no HTML part", m.ID)
		}
		_, _ = fmt.Fprint(a.Stdout, m.HTML)
		if !strings.HasSuffix(m.HTML, "\n") {
			_, _ = fmt.Fprintln(a.Stdout)
		}
		return nil
	}
	if a.flags.json {
		return a.writeJSON(m)
	}
	return a.writeMessage(m)
}

// exclusiveOutput rejects --raw, --html and --json together.
func (a *App) exclusiveOutput(raw, html bool) error {
	n := 0
	if raw {
		n++
	}
	if html {
		n++
	}
	if a.flags.json {
		n++
	}
	if n > 1 {
		return errors.New("use only one of --raw, --html and --json")
	}
	return nil
}

func formatAddress(a model.Address) string {
	name, email := cleanText(a.Name), cleanText(a.Email)
	switch {
	case name == "":
		return email
	case email == "":
		return name
	default:
		return name + " <" + email + ">"
	}
}

func formatAddresses(list []model.Address) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, formatAddress(a))
	}
	return strings.Join(parts, ", ")
}

func firstAddress(list []model.Address) string {
	if len(list) == 0 {
		return ""
	}
	return formatAddress(list[0])
}

func firstEmail(list []model.Address) string {
	if len(list) == 0 {
		return ""
	}
	return list[0].Email
}

func emails(list []model.Address) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		if a.Email != "" {
			out = append(out, a.Email)
		}
	}
	return out
}

// without returns list minus the addresses in exclude, with duplicates
// dropped.
func without(list, exclude []string) []string {
	skip := make(map[string]bool, len(exclude))
	for _, e := range exclude {
		skip[strings.ToLower(e)] = true
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		key := strings.ToLower(v)
		if v == "" || skip[key] {
			continue
		}
		skip[key] = true
		out = append(out, v)
	}
	return out
}

// cleanText drops C0 control characters, keeping tab, newline and carriage
// return so multi-line text keeps its layout.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return r
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s)
}

// oneLine keeps a value on one tab-separated field.
func oneLine(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(cleanText(s))
}
