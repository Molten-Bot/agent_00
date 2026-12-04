(function () {
  "use strict";

  const status = document.getElementById("github-issues-status");
  const disabled = document.getElementById("github-issues-disabled");
  const browser = document.getElementById("github-issues-browser");
  const repoSelect = document.getElementById("github-issues-repo");
  const searchInput = document.getElementById("github-issues-search");
  const planningFilter = document.getElementById("github-issues-planning-filter");
  const branchFilter = document.getElementById("github-issues-branch-filter");
  const branchFilterIcons = branchFilter ? Array.from(branchFilter.querySelectorAll("[data-branch-filter-icon]")) : [];
  const assigneeFilter = document.getElementById("github-issues-assignee-filter");
  const filters = document.getElementById("github-issues-filters");
  const issueList = document.getElementById("github-issues-list");
  const issueCount = document.getElementById("github-issues-count");
  const detail = document.getElementById("github-issue-detail");
  const columns = document.querySelector(".github-issues-columns");
  const resizeHandle = document.getElementById("github-issues-resize-handle");
  if (!status || !disabled || !browser || !repoSelect || !searchInput || !branchFilter || !filters || !issueList || !detail) return;

  const layoutStorageKey = "hubui.githubIssuesLayout.v1";
  const repositoryStorageKey = "hubui.githubIssuesRepository.v1";
  const assigneeStorageKey = "hubui.githubIssuesAssignee.v1";
  const branchStorageKey = "hubui.githubIssuesBranch.v1";
  const assigneeFilterLabel = "Show only issues assigned to me";
  const branchFilterOptions = branchFilterIcons.map((icon) => ({
    value: icon.dataset.branchFilterIcon,
    label: icon.dataset.branchFilterLabel,
  }));
  const branchFilterValues = new Set(branchFilterOptions.map((option) => option.value));
  let savedLayout = {};
  try { savedLayout = JSON.parse(localStorage.getItem(layoutStorageKey) || "{}"); } catch (_error) { savedLayout = {}; }

  function saveLayout() {
    try {
      const width = columns ? parseFloat(getComputedStyle(columns).getPropertyValue("--github-issues-list-width")) : NaN;
      localStorage.setItem(layoutStorageKey, JSON.stringify({ width: Number.isFinite(width) ? width : null }));
    } catch (_error) { /* Storage can be unavailable in private or embedded contexts. */ }
  }

  function setListWidth(width) {
    if (!columns || !resizeHandle) return;
    const bounds = columns.getBoundingClientRect();
    const minimum = 220;
    const maximum = Math.max(minimum, Math.min(bounds.width * 0.6, bounds.width - 320));
    const next = Math.round(Math.max(minimum, Math.min(maximum, width)));
    columns.style.setProperty("--github-issues-list-width", `${next}px`);
    resizeHandle.setAttribute("aria-valuemax", String(Math.round(maximum)));
    resizeHandle.setAttribute("aria-valuenow", String(next));
  }

  if (columns) setListWidth(Number.isFinite(Number(savedLayout.width)) ? Number(savedLayout.width) : Math.max(220, columns.clientWidth * 0.32));

  if (columns && resizeHandle) {
    let dragStartX = 0;
    let dragStartWidth = 0;
    resizeHandle.addEventListener("pointerdown", (event) => {
      if (event.button !== 0 || window.matchMedia("(max-width: 680px)").matches) return;
      event.preventDefault();
      dragStartX = event.clientX;
      dragStartWidth = resizeHandle.getBoundingClientRect().left - columns.getBoundingClientRect().left;
      columns.classList.add("is-resizing");
      resizeHandle.setPointerCapture(event.pointerId);
    });
    resizeHandle.addEventListener("pointermove", (event) => {
      if (!columns.classList.contains("is-resizing")) return;
      setListWidth(dragStartWidth + event.clientX - dragStartX);
    });
    const stopResize = () => {
      if (!columns.classList.contains("is-resizing")) return;
      columns.classList.remove("is-resizing");
      saveLayout();
    };
    resizeHandle.addEventListener("pointerup", stopResize);
    resizeHandle.addEventListener("pointercancel", stopResize);
    resizeHandle.addEventListener("keydown", (event) => {
      if (event.key === "ArrowLeft" || event.key === "ArrowRight") {
        event.preventDefault();
        const current = parseFloat(getComputedStyle(columns).getPropertyValue("--github-issues-list-width")) || columns.clientWidth * 0.32;
        setListWidth(current + (event.key === "ArrowRight" ? 24 : -24));
        saveLayout();
      } else if (event.key === "Home") {
        event.preventDefault();
        setListWidth(220);
        saveLayout();
      } else if (event.key === "End") {
        event.preventDefault();
        setListWidth(columns.clientWidth * 0.6);
        saveLayout();
      }
    });
  }

  let repositories = [];
  let currentIssues = [];
  let selectedIssue = null;
  let selectedIssueNumber = null;
  let loadingIssueNumber = null;
  const issueStarts = new Map();
  let githubIssueLinkMode = "reference";
  let requestGeneration = 0;
  let searchTimer = null;
  // Issues assigned to the signed-in account are the default view; the filter
  // button turns it off to browse every open issue in the repository.
  let assignedToMe = true;
  let todoOnly = true;
  try {
    const rememberedAssignee = localStorage.getItem(assigneeStorageKey);
    if (rememberedAssignee !== null) assignedToMe = rememberedAssignee === "true";
  } catch (_error) { /* Storage can be unavailable in private or embedded contexts. */ }
  function branchFilterValue() {
    return branchFilterValues.has(branchFilter.dataset.value) ? branchFilter.dataset.value : "all";
  }

  function setBranchFilter(value) {
    const next = branchFilterValues.has(value) ? value : "all";
    const option = branchFilterOptions.find((candidate) => candidate.value === next) || branchFilterOptions[0];
    branchFilter.dataset.value = next;
    const optionIndex = branchFilterOptions.indexOf(option);
    branchFilter.dataset.branchFilter = branchFilterOptions[(optionIndex + 1) % branchFilterOptions.length].value;
    branchFilter.setAttribute("aria-label", `Branch filter: ${option.label}`);
    branchFilter.title = option.label;
  }

  try {
    setBranchFilter(localStorage.getItem(branchStorageKey) || "all");
  } catch (_error) {
    setBranchFilter("all");
  }

  function track(name, params = {}) {
    if (typeof window.trackAnalyticsEvent === "function") window.trackAnalyticsEvent(name, params);
  }

  function issueAnalyticsParams(repo, extra = {}) {
    return {
      repo_visibility: repo?.private ? "private" : "public",
      link_mode: githubIssueLinkMode,
      source: "github_issues",
      ...extra,
    };
  }

  function setStatus(message, kind) {
    status.textContent = String(message || "");
    status.dataset.tone = kind || "";
  }

  function syncAssigneeFilter() {
    // Search runs inside the assignee filter, so the placeholder names the scope it searches.
    searchInput.placeholder = assignedToMe ? "Search issues assigned to you" : "Search this repository";
    if (!assigneeFilter) return;
    assigneeFilter.setAttribute("aria-pressed", String(assignedToMe));
    assigneeFilter.setAttribute("aria-label", assigneeFilterLabel);
    assigneeFilter.title = assigneeFilterLabel;
  }

  // Reconcile the server-rendered defaults with the stored preference now, while
  // #github-issues-browser is still hidden, so the button and the search placeholder
  // are never shown contradicting the filter that is actually applied.
  syncAssigneeFilter();

  async function requestJSON(url, options) {
    const response = await fetch(url, options || { cache: "no-store" });
    let body = null;
    try { body = await response.json(); } catch (_error) { body = null; }
    if (!response.ok || body?.ok === false) {
      const error = new Error(String(body?.error || `GitHub request failed (${response.status})`));
      error.status = response.status;
      error.body = body;
      throw error;
    }
    return body || {};
  }

  function duplicateNotice(body) {
    const requestID = body?.request_id || "(unknown)";
    const rawState = String(body?.state || "").trim();
    if (!rawState) return `Duplicate ignored; existing request ${requestID}.`;
    return `Duplicate ignored; existing request ${requestID} (${rawState.replace(/_/g, " ")}).`;
  }

  function selectedRepository() {
    return repositories.find((repo) => repo.full_name === repoSelect.value) || null;
  }

  function addText(parent, tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    node.textContent = String(text || "");
    parent.appendChild(node);
    return node;
  }

  function createLoadingIcon() {
    const icon = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    icon.classList.add("task-action-glyph-loader");
    icon.setAttribute("viewBox", "0 0 24 24");
    icon.setAttribute("fill", "none");
    icon.setAttribute("stroke", "currentColor");
    icon.setAttribute("stroke-width", "2");
    icon.setAttribute("stroke-linecap", "round");
    icon.setAttribute("stroke-linejoin", "round");
    icon.setAttribute("aria-hidden", "true");
    const circle = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    circle.setAttribute("cx", "12");
    circle.setAttribute("cy", "12");
    circle.setAttribute("r", "10");
    icon.appendChild(circle);
    const arc = document.createElementNS("http://www.w3.org/2000/svg", "path");
    arc.setAttribute("d", "M12 2a10 10 0 0 1 10 10");
    icon.appendChild(arc);
    return icon;
  }

  const markdownTags = new Set([
    "A", "BLOCKQUOTE", "BR", "CODE", "DEL", "DETAILS", "DIV", "EM", "H1", "H2", "H3", "H4", "H5", "H6",
    "HR", "IMG", "INPUT", "KBD", "LI", "MARK", "OL", "P", "PRE", "S", "STRONG", "SUB", "SUMMARY", "SUP",
    "TABLE", "TBODY", "TD", "TH", "THEAD", "TR", "UL",
  ]);
  const markdownDangerousTags = new Set(["BUTTON", "EMBED", "FORM", "IFRAME", "LINK", "META", "OBJECT", "SCRIPT", "SELECT", "STYLE", "TEXTAREA"]);
  const markdownImageHosts = new Set([
    "avatars.githubusercontent.com", "camo.githubusercontent.com", "github.com", "private-user-images.githubusercontent.com",
    "raw.githubusercontent.com", "user-images.githubusercontent.com",
  ]);

  function safeMarkdownURL(value, baseURL, protocols) {
    try {
      const parsed = new URL(String(value || ""), baseURL || window.location.href);
      return protocols.has(parsed.protocol) ? parsed.href : "";
    } catch (_error) {
      return "";
    }
  }

  function safeMarkdownImageURL(value, baseURL) {
    const src = safeMarkdownURL(value, baseURL, new Set(["https:"]));
    if (!src) return "";
    return markdownImageHosts.has(new URL(src).hostname.toLowerCase()) ? src : "";
  }

  // Marked deliberately leaves sanitizing to its caller. Issue bodies are
  // untrusted repository content, so retain Markdown structure while dropping
  // executable elements, event handlers, styles, and unsafe URL schemes.
  function sanitizeMarkdown(html, baseURL) {
    const template = document.createElement("template");
    template.innerHTML = String(html || "");
    for (const node of Array.from(template.content.querySelectorAll("*"))) {
      if (!markdownTags.has(node.tagName)) {
        if (markdownDangerousTags.has(node.tagName)) node.remove();
        else node.replaceWith(...node.childNodes);
        continue;
      }
      const attributes = Object.fromEntries(Array.from(node.attributes, (attribute) => [attribute.name.toLowerCase(), attribute.value]));
      for (const attribute of Array.from(node.attributes)) node.removeAttribute(attribute.name);
      if (node.tagName === "A") {
        const href = attributes.href ? safeMarkdownURL(attributes.href, baseURL, new Set(["http:", "https:", "mailto:"])) : "";
        if (href) {
          node.href = href;
          node.target = "_blank";
          node.rel = "noopener noreferrer";
        }
        if (attributes.title) node.title = attributes.title;
      } else if (node.tagName === "IMG") {
        const src = safeMarkdownImageURL(attributes.src, baseURL);
        if (!src) {
          node.replaceWith(document.createTextNode(attributes.alt || ""));
          continue;
        }
        node.src = src;
        node.alt = attributes.alt || "";
        if (attributes.title) node.title = attributes.title;
        node.loading = "lazy";
        node.decoding = "async";
        node.referrerPolicy = "no-referrer";
      } else if (node.tagName === "INPUT") {
        if (String(attributes.type || "").toLowerCase() !== "checkbox") {
          node.remove();
          continue;
        }
        node.type = "checkbox";
        node.disabled = true;
        node.checked = Object.hasOwn(attributes, "checked");
      } else if (node.tagName === "OL" && /^\d+$/.test(attributes.start || "")) {
        node.start = Number(attributes.start);
      } else if ((node.tagName === "TH" || node.tagName === "TD") && /^(left|center|right)$/.test(attributes.align || "")) {
        node.setAttribute("align", attributes.align);
      } else if (node.tagName === "DETAILS" && Object.hasOwn(attributes, "open")) {
        node.open = true;
      }
      const safeClass = String(attributes.class || "").split(/\s+/).filter((name) => name === "contains-task-list" || name === "task-list-item");
      if (safeClass.length) node.className = safeClass.join(" ");
    }
    return template.content;
  }

  function addMarkdown(parent, className, markdown, emptyText, baseURL) {
    const node = document.createElement("div");
    node.className = `${className} github-markdown`;
    const source = String(markdown || "");
    if (!source.trim() || typeof window.marked?.parse !== "function") {
      node.classList.add("github-markdown-plain");
      node.textContent = source || emptyText;
    } else {
      node.appendChild(sanitizeMarkdown(window.marked.parse(source, { gfm: true }), baseURL));
    }
    parent.appendChild(node);
    return node;
  }

  function setStartButtonContent(button, label) {
    const icon = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    icon.classList.add("prompt-action-icon");
    icon.setAttribute("viewBox", "0 0 24 24");
    icon.setAttribute("fill", "none");
    icon.setAttribute("stroke", "currentColor");
    icon.setAttribute("stroke-width", "2");
    icon.setAttribute("stroke-linecap", "round");
    icon.setAttribute("stroke-linejoin", "round");
    icon.setAttribute("aria-hidden", "true");
    const path = document.createElementNS("http://www.w3.org/2000/svg", "path");
    path.setAttribute("d", "m5 5 14 7-14 7V5");
    icon.appendChild(path);
    const text = document.createElement("span");
    text.className = "prompt-action-label";
    text.textContent = label;
    button.append(icon, text);
  }

  function formatLabels(labels) {
    return (Array.isArray(labels) ? labels : []).map((label) => label?.name).filter(Boolean).join(", ") || "None";
  }

  function taskLinkModeDescription(issue) {
    return githubIssueLinkMode === "close"
      ? `Issue and comments included as context · PR will close #${issue.number} on merge`
      : `Issue and comments included as context · PR will reference #${issue.number}`;
  }

  // GitHub returns UTC timestamps; this resolves them against the browser's
  // clock and timezone so every time reads in the viewer's terms.
  function formatRelativeTime(value) {
    const timestamp = Date.parse(String(value || ""));
    if (!Number.isFinite(timestamp)) return String(value || "Unknown");
    const delta = Math.max(0, Date.now() - timestamp);
    const minutes = Math.floor(delta / 60000);
    if (minutes < 1) return "just now";
    if (minutes < 60) return `${minutes} minute${minutes === 1 ? "" : "s"} ago`;
    const hours = Math.floor(minutes / 60);
    if (hours < 24) return `${hours} hour${hours === 1 ? "" : "s"} ago`;
    const days = Math.floor(hours / 24);
    if (days < 7) return `${days} day${days === 1 ? "" : "s"} ago`;
    return new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", year: "numeric" }).format(timestamp);
  }

  // The viewer's own clock time for an instant, down to the minute, in their
  // locale and timezone.
  function formatExactTime(timestamp) {
    return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(timestamp);
  }

  // Renders a timestamp as a <time> carrying the machine-readable instant.
  // Header, list, and comments all read relative, which is the form the issue
  // view already used and what a reader scanning it is after; the clock time
  // behind it stays in the tooltip and the datetime attribute.
  function addTimestamp(parent, value) {
    const timestamp = Date.parse(String(value || ""));
    // A <time> without a machine-readable datetime is invalid markup, so an
    // unparsable value degrades to a plain span rather than lying about itself.
    if (!Number.isFinite(timestamp)) return addText(parent, "span", "", formatRelativeTime(value));
    const node = addText(parent, "time", "", formatRelativeTime(value));
    node.dateTime = new Date(timestamp).toISOString();
    node.title = formatExactTime(timestamp);
    return node;
  }

  function addIssueLabels(parent, labels) {
    for (const label of Array.isArray(labels) ? labels : []) {
      const name = String(label?.name || "").trim();
      if (name) addText(parent, "span", "github-issue-label", name);
    }
  }

  // Pass a label when the avatar is the only mention of the person; without one
  // the login is already written next to it and the initials are decorative.
  function addAvatar(parent, login, label) {
    const name = String(login || "?").trim();
    const initials = name.split(/[-_\s]+/).filter(Boolean).slice(0, 2).map((part) => part[0].toUpperCase()).join("") || "?";
    const avatar = addText(parent, label ? "button" : "span", "github-issue-avatar", "");
    addText(avatar, "span", "github-issue-avatar-initials", initials);
    if (label) {
      addAvatarImage(avatar, name);
      avatar.type = "button";
      avatar.setAttribute("aria-label", label);
    } else {
      avatar.setAttribute("aria-hidden", "true");
    }
    return avatar;
  }

  // GitHub publishes every account's picture at github.com/<login>.png, so an
  // assignee chip can show the real icon even though the issue JSON carries no
  // avatar URL. It is drawn over the initials rather than instead of them: two
  // people whose logins start alike are indistinguishable as initials, and the
  // picture is what tells them apart, so the initials are only what is left
  // when the request fails, the browser is offline, or the account has no
  // picture. Only the assignee chips fetch one, because they are the only
  // place a face is the whole identification; the author byline and the
  // comments write the login out beside their initials, so a request to
  // github.com there would buy nothing and tell it who is reading.
  function addAvatarImage(avatar, login) {
    if (!login || login === "?") return;
    const image = document.createElement("img");
    image.className = "github-issue-avatar-image";
    // Decorative: the chip itself carries the name for assistive tech.
    image.alt = "";
    image.loading = "lazy";
    image.decoding = "async";
    image.referrerPolicy = "no-referrer";
    image.src = `https://github.com/${encodeURIComponent(login)}.png?size=80`;
    image.addEventListener("error", () => image.remove(), { once: true });
    avatar.appendChild(image);
  }

  function addAssignees(parent, assignees) {
    const people = (Array.isArray(assignees) ? assignees : []).filter((person) => person?.login);
    if (!people.length) {
      addText(parent, "span", "github-issue-assignee-empty", "Unassigned");
      return;
    }
    // Names appear in normal flow, below even a wrapped row of icons. This
    // works on touch and avoids a floating tooltip obscuring issue content.
    const label = document.createElement("span");
    label.className = "github-issue-assignee-label";
    label.hidden = true;
    let activeAvatar = null;
    const hideLabel = () => {
      if (activeAvatar) activeAvatar.setAttribute("aria-expanded", "false");
      activeAvatar = null;
      label.hidden = true;
      label.textContent = "";
    };
    const showLabel = (avatar, text) => {
      if (activeAvatar && activeAvatar !== avatar) activeAvatar.setAttribute("aria-expanded", "false");
      activeAvatar = avatar;
      avatar.setAttribute("aria-expanded", "true");
      label.textContent = text;
      label.hidden = false;
    };
    parent.addEventListener("mouseleave", () => {
      if (activeAvatar !== document.activeElement) hideLabel();
    });
    for (const person of people) {
      const login = String(person.login);
      const name = String(person.name || "").trim();
      const text = name ? `${login} (${name})` : login;
      const avatar = addAvatar(parent, login, text);
      avatar.setAttribute("aria-expanded", "false");
      avatar.addEventListener("mouseenter", () => {
        if (activeAvatar !== document.activeElement) showLabel(avatar, text);
      });
      avatar.addEventListener("focus", () => showLabel(avatar, text));
      avatar.addEventListener("click", () => showLabel(avatar, text));
      avatar.addEventListener("blur", () => {
        if (activeAvatar === avatar && !avatar.matches(":hover")) hideLabel();
      });
      avatar.addEventListener("keydown", (event) => {
        // Keep focus at its current tab position. Let Escape bubble so page-
        // level menus or dialogs can respond to the same key.
        if (event.key === "Escape") hideLabel();
      });
    }
    parent.appendChild(label);
  }

  function buildTaskPrompt(issue) {
    const comments = Array.isArray(issue.comments) ? issue.comments : [];
    const context = [
      `#${issue.number}: ${issue.title || "Untitled issue"}`,
      "",
      String(issue.body || "(No description provided.)"),
      "",
      "Comments:",
    ];
    if (!comments.length) context.push("(No comments.)");
    for (const comment of comments) {
      context.push(`\n${comment?.author?.login || "unknown"} · ${comment?.createdAt || ""}:`);
      context.push(String(comment?.body || ""));
    }
    return context.join("\n").trim();
  }

  function emptyIssueListHeading() {
    if (!repositories.length) return "No repositories available";
    if (!selectedRepository()) return "Choose a repository";
    if (searchInput.value.trim() || branchFilterValue() !== "all") return "No matching issues";
    return assignedToMe ? "No assigned issues" : "No open issues";
  }

  function emptyIssueListText() {
    const searching = Boolean(searchInput.value.trim());
    if (!repositories.length) return "No repositories are available for this account.";
    if (!selectedRepository()) return "Choose a repository to see its open issues.";
    if (branchFilterValue() !== "all") {
      const association = branchFilterValue() === "with" ? "with an associated branch" : "without an associated branch";
      return `No open issues ${association} match the current filters.`;
    }
    if (assignedToMe) {
      return searching
        ? "No open issues assigned to you match this search. Use the filter button to search every open issue."
        : "No open issues are assigned to you. Use the filter button to show every open issue.";
    }
    return searching ? "No open issues match this search." : "This repository has no open issues.";
  }

  function renderIssueList(issues) {
    issueList.replaceChildren();
    issueList.setAttribute("aria-busy", "false");
    const total = `${issues.length}${issues.length === 100 ? "+" : ""}`;
    if (issueCount) issueCount.textContent = total;
    if (!issues.length) {
      addText(issueList, "li", "github-issues-empty", emptyIssueListText());
      return;
    }
    for (const issue of issues) {
      const item = document.createElement("li");
      const button = document.createElement("button");
      button.type = "button";
      button.className = "github-issue-list-item";
      const selected = selectedIssueNumber === issue.number;
      button.setAttribute("aria-current", String(selected));
      button.setAttribute("aria-busy", String(loadingIssueNumber === issue.number));
      button.dataset.issueNumber = String(issue.number || "");
      button.dataset.title = String(issue.title || "");
      const title = addText(button, "strong", "github-issue-list-title", "");
      const isClosed = String(issue.state || "").toLowerCase() === "closed";
      addText(title, "span", isClosed ? "github-issue-closed-dot" : "github-issue-open-dot", isClosed ? "○" : "●");
      addText(title, "span", "", issue.title || "Untitled issue");
      if (loadingIssueNumber === issue.number) {
        const loading = addText(title, "span", "github-issue-loading task-icons-breathe", "");
        loading.setAttribute("role", "status");
        loading.setAttribute("aria-label", "Loading issue details");
        loading.appendChild(createLoadingIcon());
      }
      const meta = addText(button, "span", "github-issue-list-meta", "");
      addText(meta, "span", "", `#${issue.number}`);
      addText(meta, "span", "", "·");
      addTimestamp(addText(meta, "span", "", "updated "), issue.updatedAt);
      addIssueLabels(meta, issue.labels);
      button.addEventListener("click", () => void loadIssue(issue));
      item.appendChild(button);
      issueList.appendChild(item);
    }
  }

  function renderIssueListLoading() {
    issueList.replaceChildren();
    issueList.setAttribute("aria-busy", "true");
    if (issueCount) issueCount.textContent = "…";
    const item = document.createElement("li");
    item.className = "github-issues-loading task-icons-breathe";
    item.setAttribute("role", "status");
    item.setAttribute("aria-label", "Loading issues");
    item.appendChild(createLoadingIcon());
    issueList.appendChild(item);
  }

  function renderIssueDetail(issue, recoveryReason) {
    selectedIssue = issue;
    detail.replaceChildren();
    const repo = selectedRepository();
    const detailHeader = document.createElement("header");
    detailHeader.className = "github-issue-detail-header";
    const headingMeta = addText(detailHeader, "div", "github-issue-heading-meta", "");
    const state = String(issue.state || "open").toLowerCase();
    addText(headingMeta, "span", "github-issue-state", `● ${state === "closed" ? "Closed" : "Open"}`);
    addText(headingMeta, "span", "", repo?.full_name || "Repository");
    addText(headingMeta, "span", "", "·");
    addText(headingMeta, "span", "", `#${issue.number}`);
    addText(detailHeader, "h2", "github-issue-detail-title", issue.title || "Untitled issue");
    const labels = addText(detailHeader, "div", "github-issue-labels", "");
    addIssueLabels(labels, issue.labels);
    if (issue.url) {
      const link = document.createElement("a");
      link.className = "github-issue-link";
      link.href = issue.url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "Open on GitHub";
      link.addEventListener("click", () => track("github_issue_opened_external", issueAnalyticsParams(repo)));
      detailHeader.appendChild(link);
    }
    // Assignees and timestamps answer "who owns this and is it still moving",
    // so they close the header instead of waiting below the description.
    const metadata = document.createElement("dl");
    metadata.className = "github-issue-metadata";
    const assigneeGroup = document.createElement("div");
    addText(assigneeGroup, "dt", "", "Assignees");
    addAssignees(addText(assigneeGroup, "dd", "github-issue-assignees", ""), issue.assignees);
    metadata.appendChild(assigneeGroup);
    for (const [label, value] of [["Created", issue.createdAt], ["Updated", issue.updatedAt]]) {
      const group = document.createElement("div");
      addText(group, "dt", "", label);
      addTimestamp(addText(group, "dd", "", ""), value);
      metadata.appendChild(group);
    }
    detailHeader.appendChild(metadata);
    detail.appendChild(detailHeader);

    const detailBody = document.createElement("div");
    detailBody.className = "github-issue-detail-body";
    const author = addText(detailBody, "div", "github-issue-author", "");
    addAvatar(author, issue.author?.login);
    addText(author, "strong", "", issue.author?.login || "Unknown");
    // The header already carries Created, so the byline does not repeat it.
    addText(author, "span", "", "opened this issue");
    addMarkdown(detailBody, "github-issue-body", issue.body, "No description provided.", issue.url);
    addText(detailBody, "h3", "github-issue-comments-heading", `Comments (${(issue.comments || []).length})`);
    const comments = document.createElement("div");
    comments.className = "github-issue-comments";
    if (!issue.comments?.length) addText(comments, "p", "github-issue-comment-body", "No comments yet.");
    for (const comment of issue.comments || []) {
      const card = document.createElement("section");
      card.className = "github-issue-comment";
      const commentMeta = addText(card, "div", "github-issue-comment-meta", "");
      addAvatar(commentMeta, comment.author?.login);
      addText(commentMeta, "strong", "", comment.author?.login || "Unknown");
      addText(commentMeta, "span", "", "·");
      addTimestamp(commentMeta, comment.createdAt);
      addMarkdown(card, "github-issue-comment-body", comment.body, "", issue.url);
      comments.appendChild(card);
    }
    detailBody.appendChild(comments);
    if (String(issue.state).toLowerCase() === "open") {
      renderDraftInspection(detailBody, issue, repo);
    }

    const task = document.createElement("section");
    task.className = "github-issue-task";
    const taskHeading = addText(task, "div", "github-issue-task-heading", "");
    addText(taskHeading, "strong", "", recoveryReason ? "Workflow recovery required" : "Start a task from this issue");
    if (!recoveryReason) addText(taskHeading, "span", "github-issue-link-mode-note", taskLinkModeDescription(issue));
    const actions = document.createElement("div");
    actions.className = "prompt-actions github-issue-task-actions";
    actions.dataset.issueKey = issueKey(issue, repo);
    const taskStatus = addText(actions, "p", "submit-status submit-status-inline is-visible github-issue-task-status", "");
    taskStatus.setAttribute("role", "status");
    taskStatus.setAttribute("aria-live", "polite");
    const actionEnd = document.createElement("div");
    actionEnd.className = "prompt-actions-end";
    const start = document.createElement("button");
    start.type = "button";
    start.className = "prompt-action-button prompt-submit github-issue-start";
    setStartButtonContent(start, "Start task");
    start.addEventListener("click", () => void submitTask(issue, repo));
    actionEnd.append(start);
    actions.append(actionEnd);
    task.appendChild(actions);
    detailBody.appendChild(task);
    detail.appendChild(detailBody);
    if (recoveryReason) {
      taskStatus.textContent = recoveryReason;
      start.hidden = true;
      showRecoveryAction(actions, issue, repo);
    }
    const key = actions.dataset.issueKey;
    if (!issueStarts.has(key)) {
      let receiptID;
      try { receiptID = sessionStorage.getItem(issueStartStorageKey(key)); } catch (_error) { /* Ignore unavailable storage. */ }
      if (receiptID) {
        void submitTask(issue, repo, receiptID);
        return;
      }
    }
    if (!recoveryReason || issueStarts.get(key)?.pending) {
      renderIssueStart(actions, issue, repo);
    }
  }

  function renderDraftInspection(parent, issue, repo) {
    const section = addText(parent, "section", "github-issue-task", "");
    const button = addText(section, "button", "prompt-action-button", "Inspect draft continuation");
    button.type = "button";
    const result = addText(section, "div", "", "");
    result.setAttribute("role", "status");
    button.addEventListener("click", async () => {
      button.disabled = true;
      result.textContent = "Loading draft continuation…";
      try {
        const query = new URLSearchParams({ repo: repo.full_name });
        const status = await requestJSON(`/api/github/issues/${encodeURIComponent(issue.number)}/draft?${query}`, { cache: "no-store" });
        result.replaceChildren();
        if (status.prNumber) {
          const label = status.githubRetryAt && !status.head ? "Saved PR" : "Draft PR";
          const link = addText(result, "a", "", `${label} #${status.prNumber}`);
          link.href = `https://github.com/${repo.full_name}/pull/${status.prNumber}`;
          link.target = "_blank";
          link.rel = "noopener noreferrer";
          if (status.head) addText(result, "p", "", `Current head ${status.head.slice(0, 12)}`);
        }
        if (status.owner) addText(result, "p", "", `Claim owner ${status.owner} (attempt ${status.attempt})`);
        if (status.ownerDetail) addText(result, "p", "", status.ownerDetail);
        if (status.claimStatus) addText(result, "p", "", `Claim ${status.claimStatus.replaceAll("_", " ")}${status.requestId ? ` · task ${status.requestId}` : ""}`);
        if (status.workflow) {
          const workflowState = status.workflowState ? ` · ${status.workflowState.replaceAll("_", " ")}` : "";
          const mergePolicy = typeof status.mergeEnabled === "boolean" ? ` · automatic merge ${status.mergeEnabled ? "enabled" : "disabled"} in captured policy` : "";
          const task = status.workflowRequestId ? ` · task ${status.workflowRequestId}` : "";
          addText(result, "p", "", `Workflow ${status.workflow}${workflowState}${mergePolicy}${task}`);
        }
        addText(result, "p", "", status.reason);
        if (status.githubRetryAt) addText(result, "p", "", `GitHub cooldown until ${new Date(status.githubRetryAt).toLocaleString()}`);
        if (status.retryAt) addText(result, "p", "", `Retry scheduled for ${new Date(status.retryAt).toLocaleString()}`);
      } catch (error) {
        result.textContent = `Could not inspect draft continuation. ${error.message || "Request failed."}`;
      } finally {
        button.disabled = false;
      }
    });
  }

  function renderEmptyDetail(title, description) {
    detail.replaceChildren();
    const empty = document.createElement("div");
    empty.className = "github-issue-empty-state";
    const icon = document.createElement("span");
    icon.className = "github-issue-empty-icon";
    icon.setAttribute("aria-hidden", "true");
    const glyph = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    glyph.setAttribute("viewBox", "0 0 24 24");
    glyph.setAttribute("fill", "none");
    glyph.setAttribute("stroke", "currentColor");
    glyph.setAttribute("stroke-width", "1.8");
    glyph.setAttribute("stroke-linecap", "round");
    glyph.setAttribute("stroke-linejoin", "round");
    const ring = document.createElementNS("http://www.w3.org/2000/svg", "circle");
    ring.setAttribute("cx", "12");
    ring.setAttribute("cy", "12");
    ring.setAttribute("r", "9");
    const mark = document.createElementNS("http://www.w3.org/2000/svg", "path");
    mark.setAttribute("d", "M8 12h8");
    glyph.append(ring, mark);
    icon.appendChild(glyph);
    empty.appendChild(icon);
    addText(empty, "h2", "", title);
    addText(empty, "p", "", description);
    detail.appendChild(empty);
  }

  function issueKey(issue, repo) {
    return `${String(repo?.full_name || "").toLowerCase()}#${issue.number}`;
  }

  function issueStartStorageKey(key) {
    return `hubui.githubIssueStart.v1:${key}`;
  }

  function renderIssueStart(actions, issue, repo) {
    const key = issueKey(issue, repo);
    const start = issueStarts.get(key);
    if (!start || actions?.dataset.issueKey !== key) return;
    const status = actions.querySelector(".github-issue-task-status");
    status.textContent = start.message;
    if (start.prURL) {
      const link = document.createElement("a");
      link.href = start.prURL;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = start.message;
      status.replaceChildren(link);
    }
    actions.querySelectorAll("button").forEach(button => {
      button.disabled = start.pending || start.locked;
    });
    if (start.recoveryRequired) showRecoveryAction(actions, issue, repo);
  }

  async function waitForIssueStart(id) {
    const deadline = Date.now() + 6 * 60 * 1000;
    while (Date.now() < deadline) {
      await new Promise(resolve => window.setTimeout(resolve, 1000));
      try {
        const result = await requestJSON(`/api/github/issue-starts/${encodeURIComponent(id)}`, {
          cache: "no-store",
          signal: AbortSignal.timeout(10000),
        });
        if (result.request_id) return result;
      } catch (error) {
        if (error.status === 404) return null;
        if (error.status && error.status < 500) throw error;
      }
    }
    return null;
  }

  async function submitTask(issue, repo, receiptID = "") {
    const key = issueKey(issue, repo);
    const previousStart = issueStarts.get(key);
    if (previousStart?.pending || previousStart?.locked) return;
    const actions = () => detail.querySelector(".github-issue-task-actions");
    const update = (start) => {
      issueStarts.set(key, start);
      renderIssueStart(actions(), issue, repo);
    };
    const analyticsParams = issueAnalyticsParams(repo);
    try {
      let body;
      if (!receiptID) {
        const repoName = String(repo?.full_name || "").trim();
        const repoURL = String(repo?.html_url || (repoName ? `https://github.com/${repoName}` : "")).trim();
        if (!repoName || !repoURL) {
          update({ message: "Repository is required." });
          track("github_issue_task_validation_failed", { ...analyticsParams, validation_error: "missing_input" });
          return;
        }
        update({ pending: true, message: "Requesting task start…" });
        track("github_issue_task_started", analyticsParams);
        body = await requestJSON("/api/local-prompt", {
          method: "POST",
          headers: { "Content-Type": "application/json", "X-Agent-Task-Source": "github_issues", Prefer: "respond-async" },
          body: JSON.stringify({
            repo: repoURL,
            baseBranch: String(repo.default_branch || "").trim(),
            prompt: buildTaskPrompt(issue),
            githubIssue: {
              repository: repoName,
              number: issue.number,
              url: issue.url,
              linkMode: githubIssueLinkMode,
            },
          }),
        });
        receiptID = body.submission_id;
        if (receiptID) {
          try { sessionStorage.setItem(issueStartStorageKey(key), receiptID); } catch (_error) { /* Ignore unavailable storage. */ }
        }
      }
      if (receiptID) {
        update({ pending: true, message: "Start requested. You can leave while it queues. Find it in Current Work once queued." });
        body = await waitForIssueStart(receiptID);
        if (!body) {
          update({ message: "Start status unavailable. Check Current Work before starting again." });
          return;
        }
      }
      let message = `Task queued (${body.request_id || "request accepted"}).`;
      if (body.status === "pending") {
        if (body.retry_at) message += ` Next retry: ${new Date(body.retry_at).toLocaleString()}.`;
        if (body.wait_reason) message += ` ${body.wait_reason}`;
      }
      update({ locked: true, message });
      track("github_issue_task_succeeded", analyticsParams);
    } catch (error) {
      if (error.status === 409 && error.body?.duplicate) {
        update({ locked: true, message: duplicateNotice(error.body) });
        track("github_issue_task_duplicate", analyticsParams);
        return;
      }
      update({
        message: `Could not start task. ${error.message || "Request failed."}`,
        recoveryRequired: error.body?.recoveryRequired,
      });
      track("github_issue_task_failed", analyticsParams);
    } finally {
      if (receiptID) {
        try { sessionStorage.removeItem(issueStartStorageKey(key)); } catch (_error) { /* Ignore unavailable storage. */ }
      }
    }
  }

  function showRecoveryAction(actions, issue, repo) {
    if (actions.querySelector(".github-issue-recover")) return;
    const button = document.createElement("button");
    button.type = "button";
    button.className = "prompt-action-button github-issue-recover";
    button.textContent = "Recover / retry";
    button.addEventListener("click", async () => {
      const buttons = Array.from(actions.querySelectorAll("button"));
      const taskStatus = actions.querySelector(".github-issue-task-status");
      buttons.forEach((entry) => { entry.disabled = true; });
      let recovered = false;
      try {
        const query = new URLSearchParams({ repo: repo.full_name, number: issue.number });
        const claim = await requestJSON(`/api/github/automation/retry?${query}`, { cache: "no-store" });
        if (!window.confirm(`Retry ${repo.full_name}#${issue.number}? Confirm that its previous worker has stopped on every Agent Hub instance. The existing branch and commits will be preserved.`)) return;
        taskStatus.textContent = "Recovering task…";
        const body = await requestJSON("/api/github/automation/retry", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ repository: repo.full_name, number: issue.number, expectedClaimId: claim.expectedClaimId, confirmStopped: true }),
        });
        recovered = true;
        issueStarts.set(issueKey(issue, repo), {
          locked: true,
          message: body.prUrl ? "Verified existing pull request" : `Task queued (${body.request_id || "request accepted"}).`,
          prURL: body.prUrl,
        });
        renderIssueStart(detail.querySelector(".github-issue-task-actions"), issue, repo);
      } catch (error) {
        taskStatus.textContent = `Could not recover task: ${error.message || "request failed"}`;
      } finally {
        if (!recovered) buttons.forEach((entry) => { entry.disabled = false; });
      }
    });
    actions.querySelector(".prompt-actions-end").prepend(button);
  }

  async function loadIssue(issue) {
    const repo = selectedRepository();
    if (!repo) return;
    const { number } = issue;
    const generation = ++requestGeneration;
    selectedIssueNumber = number;
    loadingIssueNumber = number;
    renderIssueList(currentIssues);
    setStatus(`Loading issue #${number}…`);
    track("github_issue_selected", issueAnalyticsParams(repo));
    try {
      const query = new URLSearchParams({ repo: repo.full_name });
      const body = await requestJSON(`/api/github/issues/${encodeURIComponent(number)}?${query}`, { cache: "no-store" });
      if (generation !== requestGeneration) return;
      loadingIssueNumber = null;
      renderIssueDetail(body.issue, body.recoveryReason);
      renderIssueList(currentIssues);
      setStatus("");
    } catch (error) {
      if (generation === requestGeneration) {
        loadingIssueNumber = null;
        if (error.status === 429) {
          selectedIssue = null;
          detail.replaceChildren();
          const header = addText(detail, "header", "github-issue-detail-header", "");
          addText(header, "h2", "github-issue-detail-title", `#${number} ${issue.title || "Untitled issue"}`);
          if (String(issue.state).toLowerCase() === "open") {
            renderDraftInspection(addText(detail, "div", "github-issue-detail-body", ""), issue, repo);
          }
        }
        renderIssueList(currentIssues);
        setStatus(error.message || "Unable to load issue.", "error");
        track("github_issue_load_failed", issueAnalyticsParams(repo));
      }
    }
  }

  async function loadIssues() {
    if (searchTimer !== null) {
      window.clearTimeout(searchTimer);
      searchTimer = null;
    }
    const repo = selectedRepository();
    selectedIssue = null;
    selectedIssueNumber = null;
    loadingIssueNumber = null;
    currentIssues = [];
    detail.replaceChildren();
    issueList.replaceChildren();
    if (!repo) {
      renderIssueList([]);
      renderEmptyDetail("Choose a repository", "Select a repository above to browse its open issues.");
      setStatus("");
      return;
    }
    renderEmptyDetail("Choose an issue", "Select an issue to review its description, comments, and task options.");
    const generation = ++requestGeneration;
    renderIssueListLoading();
    setStatus(`Loading issues for ${repo.full_name}…`);
    const query = new URLSearchParams({ repo: repo.full_name, state: "open" });
    const searchQuery = searchInput.value.trim();
    const requestAssignedToMe = assignedToMe;
    if (searchQuery) query.set("search", searchQuery);
    if (requestAssignedToMe) query.set("assignee", "me");
    query.set("branch", branchFilterValue());
    if (todoOnly) query.set("planning", "todo");
    const analyticsParams = issueAnalyticsParams(repo, {
      has_query: Boolean(searchQuery),
      assigned_to_me: requestAssignedToMe,
      branch_filter: branchFilterValue(),
    });
    try {
      const body = await requestJSON(`/api/github/issues?${query}`, { cache: "no-store" });
      if (generation !== requestGeneration) return;
      const issues = Array.isArray(body.issues) ? body.issues : [];
      currentIssues = issues;
      renderIssueList(issues);
      track("github_issues_loaded", { ...analyticsParams, result_count: issues.length });
      // There is nothing to choose when the list came back empty, so the detail
      // pane repeats the list's reason instead of inviting a selection.
      if (!issues.length) renderEmptyDetail(emptyIssueListHeading(), emptyIssueListText());
      setStatus("");
    } catch (error) {
      if (generation === requestGeneration) {
        issueList.replaceChildren();
        issueList.setAttribute("aria-busy", "false");
        if (issueCount) issueCount.textContent = "0";
        setStatus(error.message || "Unable to load issues.", "error");
        track("github_issues_load_failed", analyticsParams);
      }
    }
  }

  const panel = document.getElementById("github-issues-panel");
  let pendingIssueList = false;
  function loadVisibleIssueList() {
    if (pendingIssueList && !document.hidden && panel.getClientRects().length) {
      pendingIssueList = false;
      void loadIssues();
    }
  }

  let initializationSequence = 0;
  async function initialize() {
    const sequence = ++initializationSequence;
    pendingIssueList = false;
    const previousRepository = repoSelect.value;
    let stage = "settings";
    try {
      const settings = await requestJSON("/api/review-settings", { cache: "no-store" });
      if (sequence !== initializationSequence) return;
      const values = settings.settings || {};
      const enabled = Boolean(values.github_issues_enabled ?? values.githubIssuesEnabled);
      const linkMode = String(values.github_issue_link_mode ?? values.githubIssueLinkMode ?? "reference").trim().toLowerCase();
      githubIssueLinkMode = linkMode === "close" ? "close" : "reference";
      if (!enabled) {
        browser.hidden = true;
        disabled.hidden = false;
        setStatus("");
        return;
      }
      disabled.hidden = true;
      browser.hidden = false;
      stage = "repositories";
      const available = window.RepositoryVisibility.repositories();
      if (available === null) {
        if (window.RepositoryVisibility.status().error) {
          setStatus("Unable to load repositories. Check repository access in Settings.", "error");
        }
        return;
      }
      repositories = available;
      repoSelect.replaceChildren();
      const placeholder = document.createElement("option");
      placeholder.value = "";
      placeholder.textContent = repositories.length ? "Select a repository" : "No repositories available";
      repoSelect.appendChild(placeholder);
      for (const repo of repositories) {
        const option = document.createElement("option");
        option.value = String(repo.full_name || "");
        option.textContent = String(repo.full_name || repo.name || "");
        repoSelect.appendChild(option);
      }
      if (!repositories.length) {
        renderIssueList([]);
        renderEmptyDetail("No repositories available", "This GitHub account has no repositories you can browse.");
        setStatus("");
        return;
      }
      const promptRepository = document.getElementById("builder-repo-select")?.value || "";
      let rememberedRepository = "";
      try { rememberedRepository = localStorage.getItem(repositoryStorageKey) || ""; } catch (_error) { /* Ignore unavailable storage. */ }
      const preferred = repositories.find((repo) => repo.full_name === previousRepository)
        || repositories.find((repo) => repo.full_name === promptRepository)
        || repositories.find((repo) => repo.full_name === rememberedRepository);
      if (preferred) {
        repoSelect.value = preferred.full_name;
        try { localStorage.setItem(repositoryStorageKey, preferred.full_name); } catch (_error) { /* Ignore unavailable storage. */ }
        pendingIssueList = true;
        loadVisibleIssueList();
      } else {
        renderIssueList([]);
        renderEmptyDetail("Choose a repository", "Select a repository above to browse its open issues.");
        setStatus("");
      }
    } catch (error) {
      setStatus(error.message || "Unable to initialize the GitHub Issues browser.", "error");
      track("github_issues_initialization_failed", { source: "github_issues", stage });
    }
  }

  repoSelect.addEventListener("change", () => {
    try {
      if (repoSelect.value) localStorage.setItem(repositoryStorageKey, repoSelect.value);
      else localStorage.removeItem(repositoryStorageKey);
    } catch (_error) { /* Ignore unavailable storage. */ }
    track("github_issues_repo_selected", { has_repository: Boolean(repoSelect.value), source: "github_issues" });
    void loadIssues();
  });
  if (assigneeFilter) {
    assigneeFilter.addEventListener("click", () => {
      assignedToMe = !assignedToMe;
      try { localStorage.setItem(assigneeStorageKey, String(assignedToMe)); } catch (_error) { /* Ignore unavailable storage. */ }
      syncAssigneeFilter();
      track("github_issues_assignee_filter_changed", { assigned_to_me: assignedToMe, source: "github_issues" });
      void loadIssues();
    });
  }
  planningFilter?.addEventListener("click", () => {
    todoOnly = !todoOnly;
    planningFilter.textContent = todoOnly ? "Todo" : "All open";
    planningFilter.setAttribute("aria-pressed", String(todoOnly));
    planningFilter.title = todoOnly ? "Show Todo issues" : "Show all open issues";
    void loadIssues();
  });
  searchInput.addEventListener("input", () => {
    if (searchTimer !== null) window.clearTimeout(searchTimer);
    searchTimer = window.setTimeout(() => {
      searchTimer = null;
      void loadIssues();
    }, 250);
  });
  branchFilter.addEventListener("click", () => {
    const currentIndex = branchFilterOptions.findIndex((option) => option.value === branchFilterValue());
    const next = branchFilterOptions[(currentIndex + 1) % branchFilterOptions.length].value;
    setBranchFilter(next);
    try { localStorage.setItem(branchStorageKey, next); } catch (_error) { /* Ignore unavailable storage. */ }
    track("github_issues_branch_filter_changed", { branch_filter: next, source: "github_issues" });
    void loadIssues();
  });
  filters.addEventListener("submit", (event) => {
    event.preventDefault();
    void loadIssues();
  });
  window.addEventListener("github-issue-link-mode-updated", (event) => {
    const mode = String(event.detail?.mode || "reference").trim().toLowerCase();
    githubIssueLinkMode = mode === "close" ? "close" : "reference";
    if (selectedIssue) {
      const note = detail.querySelector(".github-issue-link-mode-note");
      if (note) note.textContent = taskLinkModeDescription(selectedIssue);
    }
  });
  let initialization = null;
  window.initGitHubIssuesPanel = function initGitHubIssuesPanel() {
    if (!initialization) initialization = initialize();
    loadVisibleIssueList();
    return initialization;
  };
  window.addEventListener("repository-visibility-changed", () => { initialization = initialize(); });
  new IntersectionObserver(loadVisibleIssueList).observe(panel);
  document.addEventListener("visibilitychange", loadVisibleIssueList);
  void window.initGitHubIssuesPanel();
})();
