// The hero shows the final state without JavaScript; this plays how it got there.
const demo = document.getElementById("demo");
const replay = document.getElementById("replay");
let timers = [];

function play() {
  timers.forEach(clearTimeout);
  // 0: before the commit, 1: commit, 2-4: pods roll one by one.
  timers = [0, 900, 2100, 2900, 3700].map((ms, step) =>
    setTimeout(() => { demo.dataset.step = step; }, ms));
}

if (!matchMedia("(prefers-reduced-motion: reduce)").matches) {
  replay.hidden = false;
  replay.addEventListener("click", play);
  play();
}

const copy = document.getElementById("copy");
if (navigator.clipboard) {
  copy.hidden = false;
  copy.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(document.getElementById("commands").textContent);
      copy.textContent = "Copied";
    } catch {
      copy.textContent = "Select and copy";
    }
    setTimeout(() => { copy.textContent = "Copy"; }, 2000);
  });
}
