package web

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/mmrzaf/gitman/internal/ci"
)

const variablesURL = "/variables"

type variablesPage struct {
	Variables []ci.Variable
	// NewForm backs the dialog that adds a variable, EditForm the one
	// that changes a value.
	NewForm, EditForm *form
	// Dialog is "variable-new" or "variable-edit"; Editing is the name the
	// edit dialog changes.
	Dialog  string
	Editing string
	// Limit is how many variables an instance may have.
	Limit int
}

func (a *App) variablesView(w http.ResponseWriter, r *http.Request) error {
	page := variablesPage{Dialog: dialogFrom(r, "variable-new", "variable-edit")}
	if page.Dialog == "variable-edit" {
		page.Editing = r.URL.Query().Get("name")
	}
	return a.renderVariables(w, r, http.StatusOK, page)
}

func (a *App) renderVariables(w http.ResponseWriter, r *http.Request, status int, page variablesPage) error {
	variables, err := a.ci.Variables(r.Context())
	if err != nil {
		return err
	}
	page.Variables, page.Limit = variables, ci.MaxInstanceVariables
	if page.NewForm == nil {
		page.NewForm = newForm(nil)
	}
	if page.Dialog == "variable-edit" && page.EditForm == nil {
		// An edit link for a name that no longer exists opens nothing; a
		// found one opens with its current value.
		page.Dialog = ""
		for _, v := range variables {
			if v.Name == page.Editing {
				page.Dialog, page.EditForm = "variable-edit", newForm(url.Values{"name": {v.Name}, "value": {v.Value}})
			}
		}
	}
	a.render(w, r, status, "variables", "Variables", page)
	return nil
}

func (a *App) variableSet(w http.ResponseWriter, r *http.Request) error {
	if err := parseForm(w, r); err != nil {
		return err
	}
	f := newForm(r.PostForm)
	name := f.Get("name")
	// The value is kept as typed: leading or trailing spaces may be what
	// a tool reads.
	err := a.ci.SetVariable(r.Context(), name, r.PostForm.Get("value"), personFrom(r).ID)
	if failForm(f, "", err) {
		page := variablesPage{NewForm: f, Dialog: "variable-new"}
		if f.Get("mode") == "edit" {
			page = variablesPage{EditForm: f, Dialog: "variable-edit", Editing: name}
		}
		return a.renderVariables(w, r, http.StatusUnprocessableEntity, page)
	}
	if err != nil {
		return err
	}
	a.redirect(w, r, variablesURL, flashSuccess, "Saved "+name+". Runs created from now on get it.")
	return nil
}

func (a *App) variableDelete(w http.ResponseWriter, r *http.Request) error {
	if err := parseForm(w, r); err != nil {
		return err
	}
	name := r.PostForm.Get("name")
	err := a.ci.DeleteVariable(r.Context(), name, personFrom(r).ID)
	switch {
	case errors.Is(err, ci.ErrVariableNotFound):
		a.redirect(w, r, variablesURL, flashInfo, "There was no variable named "+name+".")
		return nil
	case err != nil:
		return err
	}
	a.redirect(w, r, variablesURL, flashSuccess, "Removed "+name+". Runs already created keep it.")
	return nil
}
