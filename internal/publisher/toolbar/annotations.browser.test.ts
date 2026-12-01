import { test, expect, comment, targetAnchor, withinViewport } from "./browser.fixture.ts";

test("a pin follows the same element through text edits, resize, replacement, and scrolling", async ({
  page,
  feedback,
  isMobile,
}) => {
  feedback.seed(comment(1, "Keep this label", targetAnchor));
  await feedback.open();
  const pin = page.getByRole("button", { name: "Show pinned feedback: Keep this label" });
  const target = page.locator("#target");
  const anchored = async () => {
    await expect
      .poll(
        async () => {
          const point = await pin.boundingBox();
          const element = await target.boundingBox();
          const below = (await pin.locator("..").getAttribute("data-side")) === "bottom";
          return point && element
            ? {
                x: Math.round(point.x + 6 - element.x - element.width / 2),
                y: Math.round(
                  point.y + (below ? 0 : point.height) - element.y - element.height / 2,
                ),
              }
            : undefined;
        },
        { message: "the pin tail stays at the saved fraction of the target" },
      )
      .toEqual({ x: 0, y: 0 });
  };
  await anchored();
  const original = await pin.boundingBox();
  await target.evaluate((node) => {
    node.textContent = "A new label";
  });
  await expect(target).toHaveText("A new label");
  await anchored();
  expect(await pin.boundingBox()).toEqual(original);
  await target.evaluate((node) => {
    node.style.width = "220px";
    node.style.height = "72px";
  });
  await anchored();
  await target.evaluate((node) => node.replaceWith(node.cloneNode(true)));
  await anchored();
  await pin.click();
  const dialog = page.getByRole("dialog");
  await expect(page.getByRole("heading", { name: "Keep this label" })).toBeVisible();
  await page
    .getByRole("textbox", { name: "Reply", exact: true })
    .fill("Keep this draft while moving");
  await page.locator("#app").evaluate((node, mobile) => {
    node.style.marginLeft = mobile ? "64px" : "400px";
  }, isMobile);
  await anchored();
  if (!isMobile) {
    await expect
      .poll(async () => {
        const marker = await pin.boundingBox();
        const card = await dialog.boundingBox();
        return (
          !!marker &&
          !!card &&
          card.x >= marker.x + marker.width &&
          card.x - marker.x - marker.width <= 16 &&
          Math.abs(card.y - marker.y) < 2
        );
      })
      .toBe(true);
  }
  await expect(page.getByRole("textbox", { name: "Reply", exact: true })).toHaveValue(
    "Keep this draft while moving",
  );
  await withinViewport(dialog, page);
  await page.getByRole("button", { name: "Close feedback" }).click();
  await expect(pin).toBeFocused();
  await page.evaluate(() => scrollBy(0, 20));
  await anchored();
  await page.evaluate(() => scrollTo(0, 1000));
  await expect(pin).toHaveCount(0);
  await page.evaluate(() => scrollTo(0, 0));
  await anchored();
  await target.evaluate((node) => {
    node.style.display = "none";
  });
  await expect(pin).toHaveCount(0);
  await target.evaluate((node) => {
    node.style.display = "";
  });
  await anchored();
  await target.evaluate((node) => node.remove());
  await expect(pin).toHaveCount(0);
  await feedback.openList();
  await page.getByRole("button", { name: "View Keep this label" }).click();
  await expect(page.getByRole("heading", { name: "Keep this label" })).toBeVisible();
  await expect(page.getByRole("textbox", { name: "Reply", exact: true })).toHaveValue(
    "Keep this draft while moving",
  );
});

test("pin previews are hoverable, keyboard dismissible, and highlight their target", async ({
  page,
  feedback,
  isMobile,
}) => {
  test.skip(isMobile, "hover is a pointer interaction");
  feedback.seed(comment(1, "A preview comment", targetAnchor));
  await feedback.open();
  const pin = page.getByRole("button", { name: "Show pinned feedback: A preview comment" });
  await pin.hover();
  const tooltip = page.getByRole("tooltip");
  await expect(tooltip).toContainText("Sam Rivera");
  await expect(tooltip).toContainText("A preview comment");
  await expect(page.locator(".highlight")).toHaveCount(1);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await tooltip.hover();
  await expect(tooltip).toBeVisible();
  await pin.focus();
  await page.keyboard.press("Escape");
  await expect(tooltip).toHaveCount(0);
  await expect(pin).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("heading", { name: "A preview comment" })).toBeVisible();
  await page.getByRole("button", { name: "Close feedback" }).click();
  await expect(pin).toBeFocused();
  await feedback.openList();
  await expect(page.getByRole("button", { name: "View A preview comment" })).toBeFocused();
  await expect(page.getByRole("dialog").locator("..")).toHaveCSS("position", "fixed");
});

for (const corner of ["top-left", "top-right", "bottom-left", "bottom-right"] as const) {
  test(`annotations and conversations stay in bounds at the ${corner} edge`, async ({
    page,
    feedback,
    isMobile,
  }) => {
    feedback.seed(comment(1, "Near the edge", targetAnchor));
    await feedback.open();
    if (isMobile) await page.setViewportSize({ width: 320, height: 720 });
    await page.locator("#target").evaluate((node, corner) => {
      node.style.position = "fixed";
      node.style.width = "60px";
      node.style.height = "48px";
      node.style[corner.endsWith("left") ? "left" : "right"] = "4px";
      node.style[corner.startsWith("top") ? "top" : "bottom"] = "4px";
    }, corner);
    const pin = page.getByRole("button", { name: "Show pinned feedback: Near the edge" });
    await withinViewport(pin, page);
    if (!isMobile) {
      await pin.hover();
      await withinViewport(page.getByRole("tooltip"), page);
    }
    await pin.click();
    await expect(page.getByRole("heading", { name: "Near the edge" })).toBeVisible();
    await withinViewport(page.getByRole("dialog"), page);
    await withinViewport(page.getByRole("button", { name: "Close feedback" }), page);
    await page.getByRole("button", { name: "Close feedback" }).click();
    await expect(pin).toBeVisible();
  });
}

test("paginated pins group all comments and leave the page usable behind the touch sheet", async ({
  page,
  feedback,
  isMobile,
}) => {
  test.skip(!isMobile, "touch sheet interaction");
  feedback.pageSize = 5;
  feedback.seed(
    ...Array.from({ length: 10 }, (_, index) => ({
      ...comment(index, `Comment ${index}`, targetAnchor),
      report: {
        text: `Comment ${index}`,
        created_at: "2026-10-05T00:00:00Z",
        author: { display_name: index % 2 ? "Alex Chen" : "Sam Rivera", verified: true },
      },
    })),
  );
  await feedback.open();
  const group = page.getByRole("button", { name: "Show 10 comments at this location" });
  await expect(group).toBeVisible();
  expect(feedback.requests.some((request) => request.search.includes("cursor="))).toBe(true);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(group.locator(".avatar")).toHaveText("AC");
  expect((await group.boundingBox())?.height).toBeGreaterThanOrEqual(44);
  await group.tap();
  await expect(page.locator(".feedback-row")).toHaveCount(10);
  const list = page.getByRole("region", { name: "Feedback list" });
  expect((await list.boundingBox())?.height).toBeGreaterThan(400);
  await page.getByRole("button", { name: "View Comment 0", exact: true }).scrollIntoViewIfNeeded();
  await expect.poll(() => list.evaluate((node) => node.scrollTop)).toBeGreaterThan(0);
  await page.getByRole("button", { name: "Page action" }).tap();
  await expect(page.locator("#page-action")).toHaveAttribute("data-clicks", "1");
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.getByRole("button", { name: "View Comment 0", exact: true }).tap();
  await expect(page.getByRole("heading", { name: "Comment 0", exact: true })).toBeVisible();
  await expect(group).toHaveAttribute("aria-pressed", "true");
  await expect(page.locator(".message .avatar")).toHaveText("SR");
  const target = await page.locator("#target").boundingBox();
  const sheet = await page.getByRole("dialog").boundingBox();
  expect(target && target.y + target.height).toBeLessThan(sheet?.y ?? 0);
});

test("a selected-text comment preserves its exact quote through reflow and edits", async ({
  page,
  feedback,
}) => {
  await feedback.open();
  // a cross-node DOM range gives a reproducible Unicode selection without OS text handles.
  await page.evaluate(() => {
    const start = document.querySelector("#intro")?.firstChild;
    const end = document.querySelector("#intro strong")?.firstChild;
    if (!start || !end) throw new Error("missing text fixture");
    const range = document.createRange();
    range.setStart(start, 1);
    range.setEnd(end, 5);
    document.getSelection()?.removeAllRanges();
    document.getSelection()?.addRange(range);
  });
  await page.getByRole("button", { name: "Comment on selection" }).click();
  await expect(page.locator(".draft-quote")).toHaveText("🙂 world");
  await page.getByRole("textbox", { name: "Feedback", exact: true }).fill("A wording suggestion");
  await page.getByRole("button", { name: "Send feedback" }).click();
  await expect(page.getByRole("heading", { name: "A wording suggestion" })).toBeVisible();
  const request = feedback.requests.find((request) => request.method === "POST");
  expect(request?.body).toMatchObject({ anchor: { selection: { text: "🙂 world" } } });
  await expect.poll(() => page.locator(".highlight").count()).toBeGreaterThan(0);
  const rectangles = await page.locator(".highlight").count();
  await page.getByRole("button", { name: "Close feedback" }).click();
  const pin = page.getByRole("button", { name: "Show pinned feedback: A wording suggestion" });
  await expect(pin).toBeFocused();
  // restored pin focus previews the selection; return to the page to check idle underlines.
  await page.getByRole("button", { name: "Page action" }).click();
  await expect(page.locator(".annotation-underline")).toHaveCount(rectangles);
  await pin.click();
  await page.locator("#intro").evaluate((node) => {
    node.style.width = "20px";
    node.style.overflowWrap = "anywhere";
  });
  await expect.poll(() => page.locator(".highlight").count()).toBeGreaterThan(rectangles);
  await page.locator("#intro strong").evaluate((node) => {
    if (node.firstChild) node.firstChild.textContent = "Xworld";
  });
  await expect.poll(() => page.locator(".highlight.changed").count()).toBeGreaterThan(0);
  await expect(page.locator("blockquote")).toHaveText("🙂 world");
  await page.locator("#intro strong").evaluate((node) => node.remove());
  await expect(page.locator(".highlight")).toHaveCount(0);
  await expect(pin).toBeVisible();
  await expect(page.getByRole("heading", { name: "A wording suggestion" })).toBeVisible();
});

test("touch freezes the selected range on pointerdown and keeps the draft after dismissal", async ({
  page,
  context,
  feedback,
  isMobile,
}) => {
  test.skip(!isMobile, "touch selection race");
  feedback.seed(comment(1, "Existing comment", targetAnchor));
  await feedback.open();
  await page.getByRole("button", { name: "Show pinned feedback: Existing comment" }).tap();
  await expect(page.getByRole("heading", { name: "Existing comment" })).toBeVisible();
  await page.evaluate(() => {
    const node = document.querySelector("#intro strong")?.firstChild;
    if (!node) throw new Error("missing text");
    const range = document.createRange();
    range.setStart(node, 0);
    range.setEnd(node, 3);
    document.getSelection()?.removeAllRanges();
    document.getSelection()?.addRange(range);
  });
  const hint = page.getByRole("button", { name: "Comment on selection" });
  await expect(hint).toBeVisible();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const box = await hint.boundingBox();
  await withinViewport(hint, page);
  const selected = await page.locator("#intro strong").boundingBox();
  expect(box && selected && Math.abs(box.y - selected.y)).toBeLessThan(64);
  if (!box) throw new Error("missing selection action");
  const scroll = await page.evaluate(() => scrollY);
  const touch = await context.newCDPSession(page);
  await touch.send("Input.dispatchTouchEvent", {
    type: "touchStart",
    touchPoints: [{ x: box.x + 20, y: box.y + 20 }],
  });
  await page.evaluate(() => document.getSelection()?.selectAllChildren(document.body));
  await touch.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await touch.detach();
  await expect(page.locator(".draft-quote")).toHaveText("wor");
  expect(await page.evaluate(() => scrollY)).toBe(scroll);
  await expect(page.getByRole("textbox", { name: "Feedback", exact: true })).toHaveValue("");
  await page.getByRole("button", { name: "Close feedback" }).tap();
  await feedback.openList();
  await expect(page.locator(".draft-quote")).toHaveText("wor");
});

test("selection actions stay beside multiline text at every viewport edge", async ({
  page,
  feedback,
}) => {
  await feedback.open();
  for (const corner of ["top-left", "top-right", "bottom-left", "bottom-right"]) {
    const quote = await page.locator("#intro").evaluate((node, corner) => {
      node.textContent = "Debugging a goroutine leak starts with the blocked stacks.";
      node.style.cssText = `position:fixed;width:150px;margin:0;${corner.startsWith("top") ? "top" : "bottom"}:4px;${corner.endsWith("left") ? "left" : "right"}:4px;`;
      const range = document.createRange();
      range.selectNodeContents(node);
      document.getSelection()?.removeAllRanges();
      document.getSelection()?.addRange(range);
      return range.toString();
    }, corner);
    const action = page.getByRole("button", { name: "Comment on selection" });
    await withinViewport(action, page);
    await expect(action).toHaveText("");
    const text = await page.locator("#intro").boundingBox();
    const icon = await action.boundingBox();
    expect(text && icon && (icon.y + icon.height <= text.y || icon.y >= text.y + text.height)).toBe(
      true,
    );
    await action.focus();
    await page.keyboard.press("Enter");
    await expect(page.locator(".draft-quote")).toHaveText(quote);
    await page.getByRole("button", { name: "Close feedback" }).click();
  }
});

test("a clipped text selection hides its action when a nested container scrolls", async ({
  page,
  feedback,
}) => {
  await feedback.open();
  await page.locator("#app").evaluate((node) => {
    node.style.cssText = "height:120px;overflow:auto;margin:120px 16px 0;";
    const spacer = document.createElement("div");
    spacer.style.height = "600px";
    node.append(spacer);
    const text = node.querySelector("#intro strong");
    if (!text) throw new Error("missing selected text");
    const range = document.createRange();
    range.selectNodeContents(text);
    document.getSelection()?.addRange(range);
  });
  const action = page.getByRole("button", { name: "Comment on selection" });
  await withinViewport(action, page);
  await page.locator("#app").evaluate((node) => {
    node.scrollTop = 400;
  });
  await expect(action).toBeHidden();
  await page.locator("#app").evaluate((node) => {
    node.scrollTop = 0;
  });
  await expect(action).toBeVisible();
});

test("opening a saved thread reveals its target inside a nested scroll container", async ({
  page,
  feedback,
}) => {
  feedback.seed(comment(1, "Inside the scroller", targetAnchor));
  await feedback.open();
  await page.locator("#app").evaluate((node) => {
    node.style.cssText = "height:160px;overflow:auto;margin:80px 16px 0;";
    const spacer = document.createElement("div");
    spacer.style.height = "500px";
    node.prepend(spacer);
  });
  await feedback.openList();
  await page.getByRole("button", { name: "View Inside the scroller" }).click();
  await expect(page.getByRole("heading", { name: "Inside the scroller" })).toBeVisible();
  await expect
    .poll(() => page.locator("#app").evaluate((node) => node.scrollTop))
    .toBeGreaterThan(300);
  await expect(page.locator("#target")).toBeInViewport();
});
