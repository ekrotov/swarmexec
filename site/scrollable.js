/* A box that scrolls sideways has to be reachable from the keyboard.

   The docs put wide tables in .tablewrap and wide terminal output in <pre>,
   .prompt and .cmd; the landing page's comparison table sits in
   .compare-wrap. All of them scroll with a mouse or a finger, but a <div> and
   a <pre> are not focusable, so a visitor using only a keyboard could not
   scroll them at all — the part of the table past the right edge did not
   exist for them.

   Chrome and Firefox have focused such a container by themselves since 2023.
   Safari does not, so this puts the tab stop where the browser leaves it out.
   It is set only while the box really overflows — a tab stop that scrolls
   nothing is noise in the tab order — which is why it follows the window
   being resized and the web fonts arriving.

   No role and no aria-label: a region needs a name, these boxes have no
   heading of their own to take one from, and an unnamed landmark is worse
   than no landmark. The tab stop is what WCAG 2.1.1 asks for here. An element
   that already carries a tabindex of its own is left alone. */
(function () {
  "use strict";
  var boxes = [].slice.call(
    document.querySelectorAll(".tablewrap, .compare-wrap, pre, .prompt, .cmd")
  );
  if (!boxes.length) return;

  function sync() {
    for (var i = 0; i < boxes.length; i++) {
      var b = boxes[i];
      var mine = b.hasAttribute("data-scrolltab");
      if (!mine && b.hasAttribute("tabindex")) continue;
      var over = b.scrollWidth - b.clientWidth > 1;
      if (over && !mine) {
        b.setAttribute("tabindex", "0");
        b.setAttribute("data-scrolltab", "");
      } else if (!over && mine) {
        b.removeAttribute("tabindex");
        b.removeAttribute("data-scrolltab");
      }
    }
  }

  var timer = 0;
  function later() {
    clearTimeout(timer);
    timer = setTimeout(sync, 150);
  }

  sync();
  window.addEventListener("resize", later);
  if (document.fonts && document.fonts.ready) document.fonts.ready.then(sync);
})();
