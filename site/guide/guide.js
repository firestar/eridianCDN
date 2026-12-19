// Eridian guide: optional embed mode. Opening a guide page with ?embed=1 (for
// example inside an iframe on the product site) hides the header, table of
// contents and footer so only the content shows. No other behaviour.
(function () {
  "use strict";
  if (/[?&]embed=1(?:&|$)/.test(location.search)) {
    document.documentElement.classList.add("embed");
  }
})();
