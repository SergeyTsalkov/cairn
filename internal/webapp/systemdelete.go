package webapp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"cairn/internal/deletions"
	"cairn/internal/groups"
	"cairn/internal/logbackup"
)

// deleteForm confirms Delete System Logs, or with remove Delete System.
func (s *Server) deleteForm(remove bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		return s.renderDeleteForm(c, fiber.StatusOK, remove, "")
	}
}

func (s *Server) renderDeleteForm(c fiber.Ctx, status int, remove bool, problem string) error {
	l := loginOf(c)
	id := idParam(c, "id")
	sys, err := s.groups.System(c.Context(), l.AccountID, id)
	if errors.Is(err, groups.ErrNotFound) || id == 0 {
		return s.notFound(c, "That system doesn't exist.")
	}
	if err != nil {
		return err
	}
	n, err := s.deletions.Count(c.Context(), l.AccountID, id)
	if err != nil {
		return err
	}
	backups, err := logbackup.NewStore(s.db).Get(c.Context(), l.AccountID)
	if err != nil {
		return err
	}
	title := "Delete logs of " + sys.Name
	if remove {
		title = "Delete system " + sys.Name
	}
	return s.render(c, status, "system_delete", fiber.Map{
		"Title": title, "Heading": title, "Nav": "dashboard",
		"System": sys, "Remove": remove, "Count": n, "Problem": problem, "Backups": backups != nil,
		"Back": "/systems/" + strconv.FormatInt(id, 10),
	})
}

// deleteSystem starts Delete System Logs, or with remove Delete System.
func (s *Server) deleteSystem(remove bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		l := loginOf(c)
		id := idParam(c, "id")
		sys, err := s.groups.System(c.Context(), l.AccountID, id)
		if errors.Is(err, groups.ErrNotFound) || id == 0 {
			return s.notFound(c, "That system doesn't exist.")
		}
		if err != nil {
			return err
		}
		if remove && !strings.EqualFold(strings.TrimSpace(c.FormValue("confirm")), sys.Name) {
			return s.renderDeleteForm(c, fiber.StatusUnprocessableEntity, true,
				fmt.Sprintf("Type the system's name, %s, to confirm.", sys.Name))
		}
		estimate, _ := strconv.ParseInt(c.FormValue("estimate"), 10, 64)
		_, err = s.deletions.Request(c.Context(), l.AccountID, id, remove, l.Email, estimate)
		if errors.Is(err, deletions.ErrNotFound) {
			return s.notFound(c, "That system doesn't exist.")
		}
		if err != nil {
			return err
		}
		if remove {
			return saved(c, "/", fmt.Sprintf("System %s deleted. Its logs are being deleted in the background.", sys.Name))
		}
		return saved(c, "/systems/"+strconv.FormatInt(id, 10), "Deleting this system's logs in the background. Logs arriving from now on are kept.")
	}
}
