// Follows a running job: asks for what came after the last position every
// second, and reloads the page once the job has ended.
(function () {
  var el = document.getElementById("output");
  if (!el || el.dataset.status !== "running") return;
  var next = Number(el.dataset.next);
  function poll() {
    fetch("/api/v1/jobs/" + encodeURIComponent(el.dataset.job) + "?from=" + next, { credentials: "same-origin" })
      .then(function (r) { return r.json(); })
      .then(function (j) {
        el.textContent += j.output;
        next = j.next;
        if (j.job.status !== "running") { location.reload(); return; }
        setTimeout(poll, 1000);
      })
      .catch(function () { setTimeout(poll, 3000); });
  }
  setTimeout(poll, 1000);
})();
