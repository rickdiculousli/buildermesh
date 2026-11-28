// live: the /events connection.

function parseFrame(data) {
  try {
    const f = JSON.parse(data);
    return f && typeof f.subject === "string" ? f : null;
  } catch (e) {
    return null;
  }
}

function setConn(s, host) {
  const c = document.getElementById("conn");
  c.textContent = s === "live" ? "● live" + (host ? " · " + host + " hub" : "") : s;
  c.classList.toggle("down", s === "reconnecting");
  c.classList.toggle("up", s === "live");
}

const RETRY_MS = [1000, 2000, 5000, 10000];
let retries = 0;

// connect follows /events, calling on.open at each connection, on.frame
// with every frame (replayed or live) and on.live with each live one. A
// stream the browser gave up on is opened again here with backoff.
export function connect(on) {
  const es = new EventSource("/events");
  es.onopen = () => {
    retries = 0;
    setConn("live", on.host());
    on.open();
  };
  es.onerror = () => {
    setConn("reconnecting");
    if (es.readyState !== EventSource.CLOSED) return;
    setTimeout(() => connect(on), RETRY_MS[Math.min(retries++, RETRY_MS.length - 1)]);
  };
  es.addEventListener("replay", (e) => {
    const f = parseFrame(e.data);
    if (f) on.frame(f);
  });
  es.addEventListener("live", (e) => {
    const f = parseFrame(e.data);
    if (!f) return;
    on.frame(f);
    on.live(f);
  });
}
