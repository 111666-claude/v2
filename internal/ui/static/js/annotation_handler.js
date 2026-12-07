// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/*
 * Private entry annotations (highlights + notes).
 *
 * The server renders the annotation cards for every authenticated entry page
 * (and never on the public share page). This script adds:
 *   - inline <mark> wrapping of active anchors inside the article body, using
 *     the stored context to disambiguate repeated phrases;
 *   - a selection toolbar + dialog to create a highlight with a note;
 *   - inline note editing with the optimistic version token;
 *   - deletion with the shared confirmation pattern.
 *
 * All user-controlled strings are inserted with textContent / DOM APIs so the
 * Trusted Types CSP and XSS escaping keep working.
 */

(function () {
    "use strict";

    const section = document.getElementById("entry-annotations");
    if (!section) {
        return;
    }

    const entryID = section.dataset.entryId;
    const listURL = section.dataset.listUrl;
    const createURL = section.dataset.createUrl;
    const updateBaseURL = section.dataset.updateUrl;
    const csrfToken = document.body.dataset.csrfToken || "";

    const article = document.querySelector(".entry-content");
    const listElement = section.querySelector("[data-annotation-list]");
    const countElement = section.querySelector("[data-annotation-count]");
    const toolbar = document.getElementById("annotation-selection-toolbar");
    const createButton = document.getElementById("annotation-create-button");
    const dialog = document.getElementById("annotation-create-dialog");
    const createForm = document.getElementById("annotation-create-form");
    const draftQuote = dialog ? dialog.querySelector("[data-annotation-draft-quote]") : null;
    const draftNote = document.getElementById("annotation-draft-note");
    const dialogCancel = document.getElementById("annotation-dialog-cancel");

    let draftSelectionText = "";

    function csrfHeaders(extra) {
        const headers = { "X-Csrf-Token": csrfToken };
        if (extra) {
            Object.assign(headers, extra);
        }
        return headers;
    }

    function sendJSON(method, url, body) {
        return fetch(url, {
            method: method,
            headers: csrfHeaders({ "Content-Type": "application/json", "Accept": "application/json" }),
            body: body === undefined ? null : JSON.stringify(body),
        });
    }

    function showToast(message) {
        if (typeof showToastNotification === "function") {
            showToastNotification("save", message);
        }
    }

    function updateCount() {
        if (countElement) {
            countElement.textContent = String(listElement.querySelectorAll(".annotation-card").length);
        }
    }

    /* ------------------------------------------------------------------ */
    /* Inline highlight wrapping                                           */
    /* ------------------------------------------------------------------ */

    // Collapse Unicode whitespace the same way the Go anchor engine does.
    function normalizeText(value) {
        return value.replace(/\s+/g, " ").trim();
    }

    function textNodesWithin(root) {
        const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, {
            acceptNode(node) {
                const parent = node.parentElement;
                if (!parent) {
                    return NodeFilter.FILTER_REJECT;
                }
                const tag = parent.tagName;
                if (tag === "SCRIPT" || tag === "STYLE" || tag === "NOSCRIPT") {
                    return NodeFilter.FILTER_REJECT;
                }
                if (parent.closest("mark.annotation-mark")) {
                    return NodeFilter.FILTER_REJECT;
                }
                return node.nodeValue.length > 0 ? NodeFilter.FILTER_ACCEPT : NodeFilter.FILTER_REJECT;
            },
        });

        const nodes = [];
        let current = walker.nextNode();
        while (current) {
            nodes.push(current);
            current = walker.nextNode();
        }
        return nodes;
    }

    // Find exact occurrences of quote inside individual text nodes. Most
    // article sentences live in one text node; cross-node selections are left
    // to the server-rendered quote card (the highlight is progressive).
    function findOccurrences(quote) {
        const occurrences = [];
        if (!article || !quote) {
            return occurrences;
        }
        for (const node of textNodesWithin(article)) {
            const value = node.nodeValue;
            let from = 0;
            for (;;) {
                const index = value.indexOf(quote, from);
                if (index === -1) {
                    break;
                }
                occurrences.push({ node: node, start: index, end: index + quote.length });
                from = index + quote.length;
            }
        }
        return occurrences;
    }

    // Count shared leading/trailing runes with the stored context, mirroring
    // the server-side context scoring for repeated phrases.
    function commonSuffixLength(a, b) {
        const ra = Array.from(a || "");
        const rb = Array.from(b || "");
        let count = 0;
        while (count < ra.length && count < rb.length && ra[ra.length - 1 - count] === rb[rb.length - 1 - count]) {
            count++;
        }
        return count;
    }

    function commonPrefixLength(a, b) {
        const ra = Array.from(a || "");
        const rb = Array.from(b || "");
        let count = 0;
        while (count < ra.length && count < rb.length && ra[count] === rb[count]) {
            count++;
        }
        return count;
    }

    function contextScore(occurrence, card) {
        const nodeText = occurrence.node.nodeValue;
        const before = nodeText.slice(0, occurrence.start);
        const after = nodeText.slice(occurrence.end);
        let score = 0;
        if (card.dataset.prefix) {
            score += commonSuffixLength(card.dataset.prefix, before) +
                (before.endsWith(card.dataset.prefix) ? 1000 : 0);
        }
        if (card.dataset.suffix) {
            score += commonPrefixLength(card.dataset.suffix, after) +
                (after.startsWith(card.dataset.suffix) ? 1000 : 0);
        }
        return score;
    }

    function wrapOccurrence(occurrence, annotationID) {
        const range = document.createRange();
        range.setStart(occurrence.node, occurrence.start);
        range.setEnd(occurrence.node, occurrence.end);

        const mark = document.createElement("mark");
        mark.className = "annotation-mark";
        mark.dataset.annotationId = String(annotationID);
        mark.addEventListener("click", (event) => {
            event.preventDefault();
            const card = listElement.querySelector(`[data-annotation-id="${CSS.escape(String(annotationID))}"]`);
            if (card) {
                card.scrollIntoView({ behavior: "smooth", block: "center" });
                card.classList.add("annotation-card-flash");
                setTimeout(() => card.classList.remove("annotation-card-flash"), 1600);
            }
        });

        try {
            range.surroundContents(mark);
        } catch (err) {
            // The range may overlap an existing boundary; fall back to extracting
            // contents without a wrapping mark.
            const fragment = range.extractContents();
            mark.appendChild(fragment);
            range.insertNode(mark);
        }
    }

    function applyHighlights() {
        if (!article) {
            return;
        }

        const cards = Array.from(listElement.querySelectorAll(".annotation-card"));
        // Long quotes first so sentence-level marks wrap before phrase-level ones.
        cards
            .filter((card) => card.dataset.status === "active")
            .sort((a, b) => (b.dataset.quote || "").length - (a.dataset.quote || "").length)
            .forEach((card) => {
                const quote = card.dataset.quote || "";
                const normalizedQuote = normalizeText(quote);
                if (!normalizedQuote) {
                    return;
                }

                let occurrences = findOccurrences(quote);
                if (occurrences.length === 0) {
                    // Tolerate whitespace normalization differences.
                    occurrences = findOccurrences(normalizedQuote);
                }
                if (occurrences.length === 0) {
                    // The server could relocate this anchor but the DOM text
                    // differs structurally; the card remains the visible record.
                    card.classList.add("annotation-card-unwrapped");
                    return;
                }

                let chosen = occurrences[0];
                if (occurrences.length > 1) {
                    const scored = occurrences.map((occ) => ({ occ: occ, score: contextScore(occ, card) }));
                    scored.sort((a, b) => b.score - a.score);
                    if (scored[0].score > 0) {
                        chosen = scored[0].occ;
                    } else {
                        // Same quote repeated without usable context: align by
                        // the card's document order among identical quotes.
                        const sameQuoteCards = cards.filter((c) => (c.dataset.quote || "") === quote);
                        const index = sameQuoteCards.findIndex((c) => c === card);
                        chosen = occurrences[Math.min(Math.max(index, 0), occurrences.length - 1)];
                    }
                }

                if (chosen.node.parentElement && chosen.node.parentElement.closest("mark.annotation-mark")) {
                    return;
                }
                wrapOccurrence(chosen, card.dataset.annotationId);
            });
    }

    /* ------------------------------------------------------------------ */
    /* Selection toolbar + create dialog                                   */
    /* ------------------------------------------------------------------ */

    function hideToolbar() {
        if (toolbar) {
            toolbar.hidden = true;
        }
    }

    function showToolbarAtSelection() {
        const selection = window.getSelection();
        if (!selection || selection.rangeCount === 0 || selection.isCollapsed) {
            hideToolbar();
            return;
        }

        const text = selection.toString().trim();
        if (text.length < 1) {
            hideToolbar();
            return;
        }

        const range = selection.getRangeAt(0);
        if (!article || !article.contains(range.commonAncestorContainer)) {
            hideToolbar();
            return;
        }

        const rect = range.getBoundingClientRect();
        if (rect.width === 0 && rect.height === 0) {
            hideToolbar();
            return;
        }

        draftSelectionText = text;
        toolbar.hidden = false;
        const toolbarRect = toolbar.getBoundingClientRect();
        const top = Math.max(8, rect.top - toolbarRect.height - 8);
        const left = Math.min(
            window.innerWidth - toolbarRect.width - 8,
            Math.max(8, rect.left + rect.width / 2 - toolbarRect.width / 2)
        );
        toolbar.style.position = "fixed";
        toolbar.style.top = `${top}px`;
        toolbar.style.left = `${left}px`;
        toolbar.style.zIndex = "1000";
    }

    if (article) {
        article.addEventListener("mouseup", showToolbarAtSelection);
        article.addEventListener("touchend", () => setTimeout(showToolbarAtSelection, 0), { passive: true });
        article.addEventListener("keyup", showToolbarAtSelection);
        article.addEventListener("blur", hideToolbar, true);
    }

    // Pressing the toolbar must not move focus or collapse the article
    // selection before the create button receives its click.
    if (toolbar) {
        toolbar.addEventListener("mousedown", (event) => event.preventDefault());
        toolbar.addEventListener("touchstart", (event) => event.stopPropagation(), { passive: true });
    }

    document.addEventListener("selectionchange", () => {
        const selection = window.getSelection();
        if (!selection || selection.isCollapsed) {
            // Delay so toolbar button clicks do not immediately hide it.
            setTimeout(hideToolbar, 0);
        }
    });

    document.addEventListener("click", (event) => {
        if (toolbar && !toolbar.hidden && !toolbar.contains(event.target) && article && !article.contains(event.target)) {
            hideToolbar();
        }
    });

    if (createButton && dialog) {
        createButton.addEventListener("click", () => {
            if (!draftSelectionText) {
                return;
            }
            draftQuote.textContent = draftSelectionText;
            if (draftNote) {
                draftNote.value = "";
            }
            dialog.showModal();
            if (draftNote) {
                setTimeout(() => draftNote.focus(), 0);
            }
        });
    }

    if (dialogCancel && dialog) {
        dialogCancel.addEventListener("click", () => dialog.close());
    }

    if (createForm) {
        createForm.addEventListener("submit", async (event) => {
            event.preventDefault();
            const saveButton = document.getElementById("annotation-create-save");
            const note = draftNote ? draftNote.value : "";
            if (!draftSelectionText) {
                dialog.close();
                return;
            }

            if (saveButton) {
                saveButton.disabled = true;
                saveButton.dataset.labelLoading = saveButton.dataset.labelLoading || "Saving…";
                saveButton.textContent = saveButton.dataset.labelLoading;
            }

            try {
                const response = await sendJSON("POST", createURL, { quote: draftSelectionText, note: note });
                if (response.ok || response.status === 201) {
                    dialog.close();
                    // The server re-renders the card with the authoritative
                    // range/status; reload to apply server state and marks.
                    window.location.reload();
                    return;
                }
                const payload = await response.json().catch(() => null);
                showToast(payload && payload.error_message ? payload.error_message : "Unable to save highlight");
            } catch (err) {
                showToast("Unable to save highlight");
            } finally {
                if (saveButton) {
                    saveButton.disabled = false;
                    saveButton.textContent = "Save";
                }
            }
        });
    }

    /* ------------------------------------------------------------------ */
    /* Card edit / delete                                                  */
    /* ------------------------------------------------------------------ */

    function cardFromButton(button) {
        return button.closest(".annotation-card");
    }

    function setCardEditing(card, editing) {
        const form = card.querySelector("[data-annotation-form]");
        const view = card.querySelector("[data-annotation-note-view]");
        const editButton = card.querySelector("[data-annotation-edit]");
        if (!form || !view) {
            return;
        }
        form.hidden = !editing;
        view.hidden = editing;
        if (editButton) {
            editButton.disabled = editing;
        }
        if (editing) {
            const textarea = form.querySelector("textarea");
            if (textarea) {
                textarea.focus();
                const length = textarea.value.length;
                textarea.setSelectionRange(length, length);
            }
        }
    }

    listElement.addEventListener("click", (event) => {
        const editButton = event.target.closest("[data-annotation-edit]");
        const cancelButton = event.target.closest("[data-annotation-cancel]");
        const deleteButton = event.target.closest("[data-annotation-delete]");

        if (editButton) {
            const card = cardFromButton(editButton);
            if (card) {
                setCardEditing(card, true);
            }
            return;
        }

        if (cancelButton) {
            const card = cardFromButton(cancelButton);
            if (card) {
                const textarea = card.querySelector("textarea");
                if (textarea) {
                    textarea.value = card.dataset.note || "";
                }
                setCardEditing(card, false);
            }
            return;
        }

        if (deleteButton) {
            const card = cardFromButton(deleteButton);
            if (!card) {
                return;
            }
            // Reuse Miniflux's inline yes/no confirmation widget.
            if (typeof handleConfirmationMessage === "function") {
                handleConfirmationMessage(deleteButton, (url) => deleteAnnotation(card, url));
            } else if (window.confirm(deleteButton.dataset.labelQuestion || "Delete this highlight?")) {
                deleteAnnotation(card, deleteButton.dataset.url);
            }
        }
    });

    listElement.addEventListener("submit", async (event) => {
        const form = event.target.closest("[data-annotation-form]");
        if (!form || !listElement.contains(form)) {
            return;
        }
        event.preventDefault();

        const card = form.closest(".annotation-card");
        const annotationID = card.dataset.annotationId;
        const version = parseInt(card.dataset.version, 10);
        const note = form.querySelector("textarea").value;
        const saveButton = form.querySelector("[data-annotation-save]");

        if (saveButton) {
            saveButton.disabled = true;
            saveButton.textContent = saveButton.dataset.labelLoading || "Saving…";
        }

        try {
            const response = await sendJSON("PUT", `${updateBaseURL}/${encodeURIComponent(annotationID)}`, {
                note: note,
                version: version,
            });

            if (response.ok) {
                const updated = await response.json();
                card.dataset.version = String(updated.version);
                card.dataset.note = updated.note || "";
                const noteView = card.querySelector("[data-annotation-note-view]");
                noteView.textContent = updated.note || "";
                if (!updated.note) {
                    const empty = document.createElement("span");
                    empty.className = "annotation-note-empty";
                    empty.textContent = section.dataset.noteEmpty || "";
                    noteView.appendChild(empty);
                }
                const textarea = form.querySelector("textarea");
                if (textarea) {
                    textarea.value = updated.note || "";
                }
                setCardEditing(card, false);
                showToast(section.dataset.updatedMessage || "Note updated");
                return;
            }

            if (response.status === 409) {
                showToast(section.dataset.conflictMessage || "Version conflict");
                window.location.reload();
                return;
            }

            const payload = await response.json().catch(() => null);
            showToast(payload && payload.error_message ? payload.error_message : "Unable to update note");
            setCardEditing(card, false);
        } catch (err) {
            showToast("Unable to update note");
            setCardEditing(card, false);
        } finally {
            if (saveButton) {
                saveButton.disabled = false;
                saveButton.textContent = "Save";
            }
        }
    });

    async function deleteAnnotation(card, url) {
        try {
            const response = await fetch(url, {
                method: "DELETE",
                headers: csrfHeaders({ "Accept": "application/json" }),
            });
            if (response.status === 204 || response.ok) {
                const annotationID = card.dataset.annotationId;
                document.querySelectorAll(`mark.annotation-mark[data-annotation-id="${CSS.escape(String(annotationID))}"]`)
                    .forEach((mark) => {
                        const parent = mark.parentNode;
                        while (mark.firstChild) {
                            parent.insertBefore(mark.firstChild, mark);
                        }
                        parent.removeChild(mark);
                        parent.normalize && parent.normalize();
                    });
                card.remove();
                updateCount();
                showToast(section.dataset.deletedMessage || "Highlight deleted");
                return;
            }
            if (response.status === 404) {
                card.remove();
                updateCount();
                return;
            }
            showToast("Unable to delete highlight");
        } catch (err) {
            showToast("Unable to delete highlight");
        }
    }

    // Expose the list URL for potential future sync use and initialize marks.
    void listURL;
    applyHighlights();
})();
