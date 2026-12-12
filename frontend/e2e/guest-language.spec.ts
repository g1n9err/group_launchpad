import { expect, test } from "playwright/test";

const baseURL = process.env.E2E_BASE_URL ?? "http://127.0.0.1:4199";

test("guest can switch language from the globe control in either theme", async ({ page }) => {
  await page.goto(`${baseURL}/#/`);
  await expect(page.getByRole("heading", { name: "Խմբի գործարկման բոլոր քայլերը՝ մեկ տեղում։" })).toBeVisible();

  await page.getByRole("combobox", { name: "Լեզու" }).click();
  await page.getByRole("option", { name: "English" }).click();
  await expect(page.locator("html")).toHaveAttribute("lang", "en");
  await expect(page.getByRole("heading", { name: "Bring every group launch together." })).toBeVisible();

  await page.getByRole("button", { name: "Light mode" }).click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
  await page.getByRole("combobox", { name: "Language" }).click();
  await page.getByRole("option", { name: "Русский" }).click();
  await expect(page.locator("html")).toHaveAttribute("lang", "ru");
  await expect(page.getByRole("heading", { name: "Все этапы запуска группы в одном месте." })).toBeVisible();

  await page.getByRole("button", { name: "Тёмная тема" }).click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
});
