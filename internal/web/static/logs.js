// Reads a stack's logs from the API with the form's values and shows the lines
// as they arrive. Submitting again, or Stop, ends the read in progress.
(function () {
  var form = document.getElementById("logs-form");
  var out = document.getElementById("logs-output");
  var state = document.getElementById("logs-state");
  var stop = document.getElementById("logs-stop");
  var download = document.getElementById("logs-download");
  if (!form || !out) return;
  // Keep the page light: older lines drop off the top of a long follow.
  var keep = 2 * 1024 * 1024;
  var controller = null;

  function query(extra) {
    var p = new URLSearchParams();
    new FormData(form).forEach(function (v, k) {
      if (k === "follow") { p.set("follow", "true"); } else if (String(v).trim() !== "") { p.set(k, String(v).trim()); }
    });
    if (extra) p.set(extra, "true");
    return p.toString();
  }

  function atBottom() { return window.innerHeight + window.scrollY >= document.body.scrollHeight - 40; }

  function show(follow) {
    if (controller) controller.abort();
    var mine = new AbortController();
    controller = mine;
    out.textContent = "";
    state.textContent = follow ? "following" : "loading";
    fetch("/api/v1/logs?" + query(), { credentials: "same-origin", signal: mine.signal })
      .then(function (r) {
        if (!r.ok) {
          return r.json().then(function (j) { throw new Error(j.detail || j.title || r.statusText); },
            function () { throw new Error(r.statusText); });
        }
        var reader = r.body.getReader();
        var decoder = new TextDecoder();
        function pump() {
          return reader.read().then(function (res) {
            if (res.done) {
              out.textContent += decoder.decode();
              state.textContent = out.textContent === "" ? "no lines" : "end of the logs";
              return;
            }
            var stick = atBottom();
            out.textContent += decoder.decode(res.value, { stream: true });
            if (out.textContent.length > keep) out.textContent = out.textContent.slice(-keep);
            if (stick) window.scrollTo(0, document.body.scrollHeight);
            return pump();
          });
        }
        return pump();
      })
      .catch(function (e) {
        if (e.name === "AbortError") return;
        state.textContent = "failed: " + e.message;
      });
  }

  form.addEventListener("submit", function (ev) {
    ev.preventDefault();
    history.replaceState(null, "", "?" + new URLSearchParams(new FormData(form)).toString());
    show(form.elements.follow.checked);
  });
  stop.addEventListener("click", function () {
    if (controller) controller.abort();
    controller = null;
    state.textContent = "stopped";
  });
  download.addEventListener("click", function () {
    var p = new URLSearchParams(query("download"));
    p.delete("follow");
    download.href = "/api/v1/logs?" + p.toString();
  });
  show(form.elements.follow.checked);
})();
