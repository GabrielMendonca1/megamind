# Customers

The customers and leads of a company, each tied to its projects, with the monthly
recurring revenue (MRR). Each company keeps its own, in its own database file.

## Model

One table, `customers` (migration 0006), one row a customer:

| Field | |
|---|---|
| `name` | The key, whatever the letter case. |
| `stage` | `contact`, `meeting`, `proposal`, `active` or `stopped`. A lead is a customer that is not active yet. |
| `monthly` | Whole reais a month. Of a lead, the value proposed. Null is "nobody said it yet", which is not 0. |
| `projects` | Keys of `mm_projects`. A customer has any number, also none; a project has at most one customer. |
| `next_step`, `next_on`, `note` | What comes next, when, and anything else. |
| `updated`, `updated_by` | The last change. |

The MRR is the sum of `monthly` of the active ones. It is what was agreed, not what was
paid: invoices and contracts stay where the company keeps them.

The link is on the customer, not on the project: projects are read again from GitHub, and
a lead often has no repository.

## Who sees it

Only the owners of the company:

- **The page** `/companies/<slug>/customers`, with the browser. A form that is older than
  the last change writes nothing.
- **The tool** `customers`, for the owner's personal agents. mm never offers it and the
  company refuses it to a computer, because the sessions there read what other people
  write. `list_projects` does not mention customers, for the same reason.

Not built: invoices, contracts, payments, history, currencies other than the real.
