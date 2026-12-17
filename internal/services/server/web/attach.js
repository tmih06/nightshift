async function attach() {
  const params = new URLSearchParams(location.hash.slice(1));
  history.replaceState(null, "", location.pathname);
  const res = await fetch(location.pathname, {
    method: "POST",
    headers: { "X-Nightshift-Attach": params.get("ticket") || "" },
  });
  if (!res.ok) throw new Error("The workspace link expired. Open it again from Nightshift.");
  const session = await fetch("/api/auth/session");
  if (session.ok && (await session.json()).authenticated) {
    location.replace("/");
  } else {
    location.replace("/pair#" + new URLSearchParams({ token: params.get("pair") || "" }));
  }
}

attach().catch(err => {
  document.getElementById("message").textContent = err.message;
});
