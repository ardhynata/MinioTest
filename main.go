package main

import (
	"context"
	"embed"
	"fmt"
	"html/template"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

//go:embed templates/*.html
var tplFS embed.FS

type App struct {
	Client *minio.Client
	Bucket string
	Tpl    *template.Template
}

type Row struct {
	Name         string
	Size         int64
	LastModified time.Time
	ViewURL      string
}

func main() {
	// Config via env (with sensible defaults)
	endpoint := getenv("MINIO_ENDPOINT", "127.0.0.1:9000")
	accessKey := getenv("MINIO_ACCESS_KEY", "minioadmin")
	secretKey := getenv("MINIO_SECRET_KEY", "minioadmin123")
	bucket := getenv("MINIO_BUCKET", "media")
	useSSL := getenv("MINIO_USE_SSL", "false") == "true"
	addr := getenv("APP_ADDR", ":8080")

	cl, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
	})
	if err != nil {
		log.Fatalf("minio.New: %v", err)
	}

	// Ensure bucket exists
	ctx := context.Background()
	exists, err := cl.BucketExists(ctx, bucket)
	if err != nil {
		log.Fatalf("BucketExists: %v", err)
	}
	if !exists {
		if err := cl.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			log.Fatalf("MakeBucket: %v", err)
		}
		log.Printf("Created bucket %q", bucket)
	}

	tpl := template.Must(template.ParseFS(tplFS, "templates/*.html"))

	app := &App{Client: cl, Bucket: bucket, Tpl: tpl}

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handleIndex)
	mux.HandleFunc("/list", app.handleList)
	mux.HandleFunc("/upload", app.handleUpload)
	mux.HandleFunc("/delete", app.handleDelete)
	mux.HandleFunc("/view", app.handleView) // optional redirect to presigned URL

	log.Printf("listening on %s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if err := a.Tpl.ExecuteTemplate(w, "index.html", nil); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

func (a *App) handleList(w http.ResponseWriter, r *http.Request) {
	rows, err := a.fetchRows(r.Context())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Return only the list partial (HTMX will target it)
	if err := a.Tpl.ExecuteTemplate(w, "list.html", rows); err != nil {
		http.Error(w, err.Error(), 500)
	}
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, fmt.Sprintf("ParseMultipartForm: %v", err), 400)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, fmt.Sprintf("FormFile: %v", err), 400)
		return
	}
	defer file.Close()

	// Best-effort content-type
	ct := header.Header.Get("Content-Type")
	if ct == "" {
		ext := filepath.Ext(header.Filename)
		ct = mime.TypeByExtension(ext)
		if ct == "" {
			ct = "application/octet-stream"
		}
	}

	// Upload to MinIO
	info, err := a.Client.PutObject(r.Context(), a.Bucket, header.Filename, file, header.Size, minio.PutObjectOptions{
		ContentType: ct,
	})
	if err != nil {
		http.Error(w, fmt.Sprintf("PutObject: %v", err), 500)
		return
	}
	log.Printf("uploaded: %+v", info)

	// After upload, return fresh list fragment
	a.handleList(w, r)
}

func (a *App) handleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := r.FormValue("name")
	if name == "" {
		http.Error(w, "missing name", 400)
		return
	}
	err := a.Client.RemoveObject(r.Context(), a.Bucket, name, minio.RemoveObjectOptions{})
	if err != nil {
		http.Error(w, fmt.Sprintf("RemoveObject: %v", err), 500)
		return
	}
	// Return fresh list fragment
	a.handleList(w, r)
}

// Optional: simple redirect to presigned URL, useful if you want stable /view?name=...
func (a *App) handleView(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "missing name", 400)
		return
	}
	u, err := a.Client.PresignedGetObject(r.Context(), a.Bucket, name, 15*time.Minute, nil)
	if err != nil {
		http.Error(w, fmt.Sprintf("PresignedGetObject: %v", err), 500)
		return
	}
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (a *App) fetchRows(ctx context.Context) ([]Row, error) {
	var rows []Row
	// List all objects (root). Adjust for prefixes/folders if needed.
	for object := range a.Client.ListObjects(ctx, a.Bucket, minio.ListObjectsOptions{Recursive: true}) {
		if object.Err != nil {
			return nil, object.Err
		}
		// Create presigned URL for quick "View" action
		u, err := a.Client.PresignedGetObject(ctx, a.Bucket, object.Key, 15*time.Minute, nil)
		if err != nil {
			return nil, err
		}

		log.Println("u.String(): ", u.String())

		rows = append(rows, Row{
			Name:         object.Key,
			Size:         object.Size,
			LastModified: object.LastModified,
			ViewURL:      u.String(),
		})
	}
	return rows, nil
}
