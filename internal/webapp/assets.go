package webapp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/gofiber/fiber/v3"
)

// Static files are linked with a hash of their contents, like
// /static/app.css?v=3f9c1a07b2, so browsers can cache them indefinitely
// and still fetch a file again as soon as a deploy changes it.

// assetHashes maps each static file's name, like "app.css", to the first
// 10 hex digits of its SHA-256. The files are built into the binary, so
// this is worked out once.
var assetHashes = func() map[string]string {
	m := map[string]string{}
	err := fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := staticFS.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		m[strings.TrimPrefix(p, "static/")] = hex.EncodeToString(sum[:])[:10]
		return nil
	})
	if err != nil {
		panic(err)
	}
	return m
}()

// assetURL is the versioned URL of a static file, for the templates'
// {{asset "app.css"}}.
func assetURL(name string) (string, error) {
	h, ok := assetHashes[name]
	if !ok {
		return "", fmt.Errorf("no static file %q", name)
	}
	return "/static/" + name + "?v=" + h, nil
}

// assetRefRe finds {{asset "name"}} in templates.
var assetRefRe = regexp.MustCompile(`\{\{-?\s*asset\s+"([^"]+)"`)

// checkAssetRefs makes a misspelled {{asset}} name fail at startup rather
// than when a page using it is first shown.
func checkAssetRefs() error {
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return err
	}
	for _, n := range names {
		b, err := templateFS.ReadFile(n)
		if err != nil {
			return err
		}
		for _, m := range assetRefRe.FindAllStringSubmatch(string(b), -1) {
			if _, ok := assetHashes[m[1]]; !ok {
				return fmt.Errorf("%s: {{asset %q}}: no such file in static/", n, m[1])
			}
		}
	}
	return nil
}

// assetCache lets browsers keep a static file for a year when it was asked
// for by its current hash. Other requests keep the short default, so an
// old page asking for an old hash can't pin new contents.
func assetCache(c fiber.Ctx) error {
	name := strings.TrimPrefix(c.Path(), "/static/")
	if v := c.Query("v"); v != "" && v == assetHashes[name] && c.Response().StatusCode() == fiber.StatusOK {
		c.Set(fiber.HeaderCacheControl, "public, max-age=31536000, immutable")
	}
	return nil
}
