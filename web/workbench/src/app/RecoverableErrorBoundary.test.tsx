import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { RecoverableErrorBoundary } from "./RecoverableErrorBoundary";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("offers a retry after a rendering failure and displays the recovered content", () => {
  vi.spyOn(console, "error").mockImplementation(() => {});
  let unavailable = true;
  function Content() {
    if (unavailable) throw new Error("temporary render failure");
    return <p>内容已恢复</p>;
  }
  render(<RecoverableErrorBoundary><Content /></RecoverableErrorBoundary>);
  expect(screen.getByRole("alert")).toHaveTextContent("页面暂时无法显示");

  unavailable = false;
  fireEvent.click(screen.getByRole("button", { name: "重试" }));
  expect(screen.getByText("内容已恢复")).toBeVisible();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});
