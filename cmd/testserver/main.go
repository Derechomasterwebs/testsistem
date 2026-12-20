package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Derechomasterwebs/testsistem/internal/auth"
	"github.com/Derechomasterwebs/testsistem/internal/config"
	"github.com/Derechomasterwebs/testsistem/internal/db"
	"github.com/Derechomasterwebs/testsistem/internal/importer"
	"github.com/Derechomasterwebs/testsistem/internal/search"
	"github.com/Derechomasterwebs/testsistem/internal/web"
)

var (
	Version = "0.1.0-dev"
	Commit  = "local"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	switch os.Args[1] {
	case "serve":
		cmdServe(os.Args[2:])
	case "access":
		cmdAccess(os.Args[2:])
	case "import-github":
		cmdImportGitHub(os.Args[2:])
	case "import-dir":
		cmdImportDir(os.Args[2:])
	case "reindex":
		cmdReindex(os.Args[2:])
	case "backup":
		cmdBackup(os.Args[2:])
	case "version":
		fmt.Printf("testserver %s (%s)\n", Version, Commit)
	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`testserver — Apuntes, Esquemas y Tests de Derecho

Comandos:
  serve [--env /etc/testserver/testserver.env]   Arranca el servidor HTTP y el bot de Telegram
  access [--ttl 72h] [--label pc]                Genera un token temporal para /admin
  access list                                    Lista tokens activos
  access revoke <id|all>                         Revoca uno o todos los tokens
  import-github --repo owner/repo [--branch main] [--token ...]
  import-dir --path /ruta/al/repo/tests          Importa desde una copia local (sin audios)
  reindex                                        Reconstruye el índice SQLite FTS5
  backup /ruta/tests.db                          Copia en caliente de SQLite (VACUUM INTO)
  version                                        Muestra versión y commit`)
}

func openConfiguredDB(envPath string) (config.Config, *db.DB) {
	cfg := config.Load(envPath)
	if err := cfg.EnsureDirs(); err != nil {
		log.Fatalf("crear directorios: %v", err)
	}
	database, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("abrir SQLite: %v", err)
	}
	if ov, err := database.GetAllConfig(context.Background()); err == nil {
		cfg.ApplyOverrides(ov)
	}
	return cfg, database
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	envPath := fs.String("env", "", "Ruta al archivo .env")
	_ = fs.Parse(args)

	cfg, database := openConfiguredDB(*envPath)
	defer database.Close()

	srv, err := web.NewServer(cfg, database, Version)
	if err != nil {
		log.Fatalf("inicializar servidor: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.StartBackground(ctx)

	httpSrv := &http.Server{
		Addr:         cfg.ListenAddr,
		Handler:      srv.Handler(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		log.Printf("testserver %s escuchando en %s (DB: %s)", Version, cfg.ListenAddr, cfg.DBPath)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

func cmdAccess(args []string) {
	_, database := openConfiguredDB("")
	defer database.Close()
	store := auth.NewStore(database)
	ctx := context.Background()

	if len(args) > 0 && args[0] == "list" {
		tokens, err := store.List(ctx, false)
		if err != nil {
			log.Fatalf("listar tokens: %v", err)
		}
		if len(tokens) == 0 {
			fmt.Println("No hay tokens activos.")
			return
		}
		for _, t := range tokens {
			fmt.Printf("#%d  label=%q  expira=%s\n", t.ID, t.Label, t.ExpiresAt.Format(time.RFC3339))
		}
		return
	}
	if len(args) > 1 && args[0] == "revoke" {
		if args[1] == "all" {
			n, err := store.RevokeAll(ctx)
			if err != nil {
				log.Fatalf("revocar todos: %v", err)
			}
			fmt.Printf("Revocados %d tokens.\n", n)
			return
		}
		id, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			log.Fatalf("id inválido: %s", args[1])
		}
		if err := store.Revoke(ctx, id); err != nil {
			log.Fatalf("revocar token: %v", err)
		}
		fmt.Printf("Token #%d revocado.\n", id)
		return
	}

	fs := flag.NewFlagSet("access", flag.ExitOnError)
	ttlStr := fs.String("ttl", "72h", "Duración del token")
	label := fs.String("label", "cli", "Etiqueta identificativa")
	_ = fs.Parse(args)
	ttl, err := time.ParseDuration(*ttlStr)
	if err != nil {
		log.Fatalf("TTL inválido: %v", err)
	}
	raw, info, err := store.Create(ctx, ttl, *label)
	if err != nil {
		log.Fatalf("crear token: %v", err)
	}
	fmt.Printf("Token admin generado (#%d, expira %s):\n\n  %s\n\nÚsalo en /admin/login\n", info.ID, info.ExpiresAt.Format(time.RFC3339), raw)
}

func cmdImportGitHub(args []string) {
	fs := flag.NewFlagSet("import-github", flag.ExitOnError)
	repo := fs.String("repo", "Derechomasterwebs/tests", "Repositorio GitHub owner/repo")
	branch := fs.String("branch", "main", "Rama")
	token := fs.String("token", os.Getenv("GITHUB_TOKEN"), "Token GitHub (opcional si el repo es público)")
	envPath := fs.String("env", "", "Ruta al archivo .env")
	_ = fs.Parse(args)

	_, database := openConfiguredDB(*envPath)
	defer database.Close()

	stats, err := importer.ImportFromGitHub(context.Background(), database, *repo, *branch, *token)
	if err != nil {
		log.Fatalf("importar desde GitHub: %v", err)
	}
	fmt.Printf("OK: %d asignaturas, %d apuntes, %d esquemas, %d bancos (%d preguntas nuevas). Audios omitidos.\n",
		stats.Asignaturas, stats.Apuntes, stats.Esquemas, stats.BancosTest, stats.Preguntas)
}

func cmdImportDir(args []string) {
	fs := flag.NewFlagSet("import-dir", flag.ExitOnError)
	path := fs.String("path", "", "Ruta local al repo tests")
	envPath := fs.String("env", "", "Ruta al archivo .env")
	_ = fs.Parse(args)
	if *path == "" {
		log.Fatalf("indica --path /ruta/al/repo/tests")
	}
	_, database := openConfiguredDB(*envPath)
	defer database.Close()

	stats, err := importer.ImportFromDir(context.Background(), database, *path)
	if err != nil {
		log.Fatalf("importar directorio: %v", err)
	}
	fmt.Printf("OK: %d asignaturas, %d apuntes, %d esquemas, %d bancos (%d preguntas nuevas). Audios omitidos.\n",
		stats.Asignaturas, stats.Apuntes, stats.Esquemas, stats.BancosTest, stats.Preguntas)
}

func cmdReindex(args []string) {
	_, database := openConfiguredDB("")
	defer database.Close()
	n, err := search.RebuildAll(context.Background(), database)
	if err != nil {
		log.Fatalf("reindex: %v", err)
	}
	fmt.Printf("Índice FTS5 reconstruido (%d documentos).\n", n)
}

func cmdBackup(args []string) {
	if len(args) < 1 {
		log.Fatalf("uso: testserver backup /ruta/destino.db")
	}
	_, database := openConfiguredDB("")
	defer database.Close()
	if err := database.Backup(context.Background(), args[0]); err != nil {
		log.Fatalf("backup: %v", err)
	}
	fmt.Printf("Backup creado en %s\n", args[0])
}
