// Live job log and copy buttons; everything else is htmx and Alpine.
(function () {
  var log = document.querySelector("pre[data-stream]");
  if (log) {
    var source = new EventSource(log.dataset.stream);
    source.onopen = function () { log.textContent = ""; }; // a reconnect resends everything
    source.onmessage = function (e) {
      var follow = log.scrollTop + log.clientHeight >= log.scrollHeight - 30;
      log.appendChild(document.createTextNode(e.data + "\n"));
      if (follow) log.scrollTop = log.scrollHeight;
    };
    source.addEventListener("done", function () {
      source.close();
      setTimeout(function () { location.reload(); }, 800);
    });
  }
  document.addEventListener("click", function (e) {
    var button = e.target.closest("[data-copy]");
    if (!button) return;
    var field = document.getElementById(button.dataset.copy);
    field.select();
    // navigator.clipboard needs HTTPS; fall back for plain HTTP over a VPN.
    var copied = navigator.clipboard
      ? navigator.clipboard.writeText(field.value)
      : Promise[document.execCommand("copy") ? "resolve" : "reject"]();
    copied.then(function () { button.textContent = "Copied"; }, function () { button.textContent = "Press Ctrl+C"; });
  });
})();
