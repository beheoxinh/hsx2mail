package sync

import (
	"bufio"
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/beheoxinh/hsx2mail/internal/account"
	"github.com/beheoxinh/hsx2mail/internal/database"
	"github.com/beheoxinh/hsx2mail/internal/folder"
	imapPkg "github.com/beheoxinh/hsx2mail/internal/imap"
	"github.com/beheoxinh/hsx2mail/internal/message"
)

func startStubFolderIMAPServer(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = c.Write([]byte("* OK [CAPABILITY IMAP4rev1] ready\r\n"))
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) < 2 {
						continue
					}
					tag, cmd := fields[0], strings.ToUpper(fields[1])
					switch cmd {
					case "CAPABILITY":
						_, _ = c.Write([]byte("* CAPABILITY IMAP4rev1\r\n"))
						_, _ = c.Write([]byte(tag + " OK CAPABILITY completed\r\n"))
					case "LOGIN":
						_, _ = c.Write([]byte(tag + " OK LOGIN completed\r\n"))
					case "LIST":
						_, _ = c.Write([]byte(`* LIST () "/" "INBOX"` + "\r\n"))
						_, _ = c.Write([]byte(tag + " OK LIST completed\r\n"))
					case "LSUB":
						_, _ = c.Write([]byte(`* LSUB () "/" "INBOX"` + "\r\n"))
						_, _ = c.Write([]byte(tag + " OK LSUB completed\r\n"))
					case "STATUS":
						_, _ = c.Write([]byte(`* STATUS "INBOX" (MESSAGES 42 UNSEEN 5 UIDNEXT 100 UIDVALIDITY 999 HIGHESTMODSEQ 777)` + "\r\n"))
						_, _ = c.Write([]byte(tag + " OK STATUS completed\r\n"))
					case "LOGOUT":
						_, _ = c.Write([]byte("* BYE\r\n"))
						_, _ = c.Write([]byte(tag + " OK LOGOUT completed\r\n"))
						return
					default:
						_, _ = c.Write([]byte(tag + " OK\r\n"))
					}
				}
			}(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return addr.IP.String(), addr.Port
}

// TestSyncFolders_PreservesUIDValidityAndHighestModSeq verifies SyncFolders updates
// message counts without overwriting UIDValidity or HighestModSeq (which would
// mask mailbox recreations or skip legitimate CONDSTORE deltas in SyncMessages).
func TestSyncFolders_PreservesUIDValidityAndHighestModSeq(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "folders-sync.db")
	db, err := database.Open(dbPath)
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	accStore := account.NewStore(db)
	folderStore := folder.NewStore(db)
	msgStore := message.NewStore(db)
	attStore := message.NewAttachmentStore(db)

	accCfg := &account.AccountConfig{
		Name:        "Test",
		DisplayName: "Test",
		Email:       "test@example.com",
		Username:    "test@example.com",
		IMAPHost:    "127.0.0.1",
		IMAPPort:    1143,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    1025,
		AuthType:    account.AuthPassword,
	}
	acc, err := accStore.Create(accCfg)
	if err != nil {
		t.Fatalf("accStore.Create: %v", err)
	}

	inbox := &folder.Folder{
		AccountID:     acc.ID,
		Name:          "INBOX",
		Path:          "INBOX",
		Type:          folder.TypeInbox,
		UIDValidity:   111,
		HighestModSeq: 222,
	}
	if err := folderStore.Create(inbox); err != nil {
		t.Fatalf("folderStore.Create: %v", err)
	}

	host, port := startStubFolderIMAPServer(t)
	pool := imapPkg.NewPool(imapPkg.DefaultPoolConfig(), func(string) (*imapPkg.ClientConfig, error) {
		c := imapPkg.DefaultConfig()
		c.Host = host
		c.Port = port
		c.Security = imapPkg.SecurityNone
		c.AuthType = imapPkg.AuthTypePassword
		c.Username = "u"
		c.Password = "p"
		c.ConnectTimeout = 5 * time.Second
		return &c, nil
	})
	t.Cleanup(pool.CloseAll)

	eng := NewEngine(pool, accStore, folderStore, msgStore, attStore)
	if err := eng.SyncFolders(context.Background(), acc.ID); err != nil {
		t.Fatalf("SyncFolders: %v", err)
	}

	got, err := folderStore.Get(inbox.ID)
	if err != nil {
		t.Fatalf("folderStore.Get: %v", err)
	}
	if got.TotalCount != 42 || got.UnreadCount != 5 {
		t.Errorf("counts = (%d, %d), want (42, 5)", got.TotalCount, got.UnreadCount)
	}
	if got.UIDValidity != 111 {
		t.Errorf("UIDValidity overwritten to %d, want 111", got.UIDValidity)
	}
	if got.HighestModSeq != 222 {
		t.Errorf("HighestModSeq overwritten to %d, want 222", got.HighestModSeq)
	}
}
