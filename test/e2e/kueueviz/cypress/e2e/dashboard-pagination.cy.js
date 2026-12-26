/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// The backend runner seeds these namespaces in Kind. No auth or socket stubs:
// this covers the browser, backend query handling, cache, and Kubernetes objects.
describe("Dashboard workload pagination", () => {
  it(
    "pages real workloads and resets on namespace and size changes",
    { defaultCommandTimeout: 15000 },
    () => {
      cy.visit("/");
      cy.get('[role="combobox"][aria-label="Filter by namespace"]').click();
      cy.get('[role="option"]').contains("kueueviz-pagination-a").click();
      cy.contains("1–25 of 31").should("be.visible");
      cy.contains("Total Workloads").next().should("have.text", "31");
      cy.contains("Completed Workloads").next().should("have.text", "0");
      cy.get('a[href^="/workload/"]:visible').should("have.length", 25);
      cy.get('button[aria-label="Go to next page"]').click();
      cy.contains("26–31 of 31").should("be.visible");
      cy.get('a[href="/workload/kueueviz-pagination-a/wl-025"]').should("be.visible");
      cy.get('a[href^="/workload/"]:visible').should("have.length", 6);
      cy.contains("Total Workloads").next().should("have.text", "31");
      cy.get('[role="combobox"]').last().click();
      cy.get('[role="option"]').contains("50").click();
      cy.contains("1–31 of 31").should("be.visible");
      cy.get('a[href^="/workload/"]:visible').should("have.length", 31);
      cy.get('button[aria-label="Go to next page"]').should("be.disabled");
      cy.get('[role="combobox"][aria-label="Filter by namespace"]').click();
      cy.get('[role="option"]').contains("kueueviz-pagination-b").click();
      cy.contains("1–30 of 30").should("be.visible");
      cy.contains("Total Workloads").next().should("have.text", "30");
      cy.get('a[href^="/workload/"]:visible').should("have.length", 30);
      cy.get('a[href="/workload/kueueviz-pagination-a/wl-000"]').should("not.exist");
    }
  );
});
