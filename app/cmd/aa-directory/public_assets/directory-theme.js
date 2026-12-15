// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

// The directory's light/dark toggle (#1520), loaded in the head of both
// public pages from this server only. With no stored choice the page follows
// the system appearance (directory.css, also without this script). A choice
// made with the toggle is stored on this origin and set as data-theme on the
// root element before the page is painted, so it holds across reloads and
// between the pages. The "js" class shows the toggle, which needs this script.
(function () {
  "use strict";
  var KEY = "aa-directory-theme";
  var root = document.documentElement;
  root.classList.add("js");

  function stored() {
    try {
      var v = window.localStorage.getItem(KEY);
      return v === "light" || v === "dark" ? v : null;
    } catch (e) {
      return null;
    }
  }

  var choice = stored();
  if (choice) {
    root.setAttribute("data-theme", choice);
  }

  var media = window.matchMedia ? window.matchMedia("(prefers-color-scheme: dark)") : null;

  // The appearance shown now: the visitor's choice, or the system's.
  function current() {
    var t = root.getAttribute("data-theme");
    if (t === "light" || t === "dark") {
      return t;
    }
    return media && media.matches ? "dark" : "light";
  }

  // The button is named "Dark mode"; aria-pressed says whether dark is on,
  // and the tooltip names what a press does next.
  function label(button) {
    var dark = current() === "dark";
    button.setAttribute("aria-pressed", dark ? "true" : "false");
    button.setAttribute("title", dark ? "Switch to light mode" : "Switch to dark mode");
  }

  function ready() {
    var button = document.querySelector("[data-theme-toggle]");
    if (!button) {
      return;
    }
    label(button);
    button.addEventListener("click", function () {
      var next = current() === "dark" ? "light" : "dark";
      root.setAttribute("data-theme", next);
      try {
        window.localStorage.setItem(KEY, next);
      } catch (e) {
        // Storage refused: the choice holds for this page only.
      }
      label(button);
    });
    if (media) {
      var follow = function () {
        label(button);
      };
      if (media.addEventListener) {
        media.addEventListener("change", follow);
      } else if (media.addListener) {
        media.addListener(follow);
      }
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", ready);
  } else {
    ready();
  }
})();
